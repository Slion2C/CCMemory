//go:build windows

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/devices"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/sessions"
	"github.com/coder/websocket"
)

func TestRealRunnersRestoreAcrossPathsAndDeliverQueuedInput(t *testing.T) {
	dir := t.TempDir()
	workerBin := filepath.Join(dir, "agentrepo.exe")
	build := exec.Command("go", "build", "-o", workerBin, "./cmd/agentrepo")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("worker: %v %s", err, out)
	}
	fakeSource := filepath.Join(dir, "fake.go")
	fakeBin := filepath.Join(dir, "fake.exe")
	code := `package main
import("os";"fmt";"bufio";"strings")
func main(){a:=strings.Join(os.Args[1:]," ");if strings.Contains(a,"--version"){fmt.Println("2.1.316 (Claude Code)");return};if a=="auth status"{fmt.Println("{\"loggedIn\":true,\"authMethod\":\"test\"}");return};fmt.Println("PTY_READY");s:=bufio.NewScanner(os.Stdin);for s.Scan(){fmt.Println("RECEIVED::"+s.Text())}}
`
	if err := os.WriteFile(fakeSource, []byte(code), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", fakeBin, fakeSource).CombinedOutput(); err != nil {
		t.Fatalf("fake: %v %s", err, out)
	}
	cwdA := repoFixture(t, "https://host/org/relay")
	cwdB := filepath.Join(t.TempDir(), "other-path")
	repoGit(t, filepath.Dir(cwdB), "clone", "--no-hardlinks", cwdA, cwdB)
	repoGit(t, cwdB, "config", "remote.origin.url", "https://host/org/relay")
	homeA, homeB, homeOriginal := t.TempDir(), t.TempDir(), t.TempDir()
	sourcePath := filepath.Join(homeA, "projects", claude.EncodeProjectDir(cwdA), nativeID+".jsonl")
	os.MkdirAll(filepath.Dir(sourcePath), 0700)
	encoded, _ := json.Marshal(cwdA)
	record := []byte(`{"type":"user","sessionId":"` + nativeID + `","cwd":` + string(encoded) + `,"version":"2.1.316","message":{"role":"user","content":"source history"}}` + "\n")
	if err := os.WriteFile(sourcePath, record, 0600); err != nil {
		t.Fatal(err)
	}
	// A pre-existing copy with the same native UUID must remain untouched. It
	// lives in a separate native home that the target Runner does not scan, so
	// production cannot adopt it as the handoff target's copy: the exact target
	// copy for this handoff is the staged managed-home copy the proof binds.
	originalTargetPath := filepath.Join(homeOriginal, "projects", claude.EncodeProjectDir(cwdB), nativeID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(originalTargetPath), 0700); err != nil {
		t.Fatal(err)
	}
	encodedB, _ := json.Marshal(cwdB)
	originalTarget := bytes.ReplaceAll(record, encoded, encodedB)
	if err := os.WriteFile(originalTargetPath, originalTarget, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hubDir := t.TempDir()
	hub := start(t, ctx, Config{Kind: Hub, Port: 0, DataDir: hubDir, Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword, RecoveryVerificationEnabled: true}})
	defer func() { cancel(); hub.wait(t) }()
	addr := hub.info.Addr
	hubURL := "http://" + addr
	cookie := loginAdmin(t, addr)
	// Lose one response AFTER Hub commits target import/activation. The
	// Runner must query durable state without dropping its healthy control WS.
	targetURL, _ := url.Parse("http://" + addr)
	proxy := httputil.NewSingleHostReverseProxy(targetURL)
	direct := proxy.Director
	proxy.Director = func(r *http.Request) { direct(r); r.Host = addr }
	var lost atomic.Bool
	proxy.ModifyResponse = func(res *http.Response) error {
		if res.StatusCode == 200 && res.Request.Header.Get("X-Test-Lose-Reply") == "yes" && lost.CompareAndSwap(false, true) {
			return fmt.Errorf("test: committed reply lost")
		}
		return nil
	}
	faultProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/executions/") {
			raw, _ := io.ReadAll(r.Body)
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var q sessions.ExecutionRequest
			if json.Unmarshal(raw, &q) == nil && q.Action == "transfer_report" && q.Report != nil && q.Report.Phase == "importing" {
				r.Header.Set("X-Test-Lose-Reply", "yes")
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer faultProxy.Close()
	dataA, dataB := t.TempDir(), t.TempDir()
	for _, spec := range []struct{ name, home, data string }{{"A", homeA, dataA}, {"B", homeB, dataB}} {
		// Pairing a wildcard grant requires explicit confirmation under the new authorization rules.
		_, raw := hubJSON(t, addr, "POST", "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"`+spec.name+`","allowedRepos":["*"],"confirmAllRepos":true}`)
		var pairing struct{ Token string }
		json.Unmarshal(raw, &pairing)
		interval := 100 * time.Millisecond
		runnerHubURL := faultProxy.URL
		if spec.name == "A" {
			// Leave enough time for the terminal relay to disconnect and retry
			// before the source observes stopping on its control poll.
			interval = 5 * time.Second
			runnerHubURL = hubURL
		}
		runnerCtx, stop := context.WithCancel(context.Background())
		// Test-only fixtures: protocol flow with a simulated CLI. The production
		// recovery engine and the production Hub checkpoint verifier are used, so
		// the final package is a real partial checkpoint with a real code binding;
		// no injected "verified" label or synthetic Hub verifier exists here.
		p := start(t, runnerCtx, Config{Kind: Runner, DataDir: spec.data, RefreshInterval: interval, AgentConfig: AgentConfig{ClaudeHome: spec.home, ClaudeBin: fakeBin, CodexBin: filepath.Join(dir, "missing")}, RunnerConfig: RunnerConfig{HubURL: runnerHubURL, PairToken: pairing.Token, DeviceName: spec.name, WorkerExecutable: workerBin}})
		defer func() { stop(); p.wait(t) }()
	}
	var ds struct{ Devices []devices.Device }
	_, raw := hubJSON(t, addr, "GET", "/api/hub/devices", cookie, "")
	json.Unmarshal(raw, &ds)
	if len(ds.Devices) != 2 {
		t.Fatalf("devices %s", raw)
	}
	a, b := ds.Devices[0], ds.Devices[1]
	if a.Name != "A" {
		a, b = b, a
	}
	native := sessions.Key("claude", nativeID)
	executionKey := "platform-claude-" + nativeID
	post := func(q sessions.ExecutionRequest) sessions.ExecutionView {
		t.Helper()
		raw, _ := json.Marshal(q)
		status, body := hubJSON(t, addr, "POST", "/api/hub/executions/"+executionKey, cookie, string(raw))
		if status != 200 {
			t.Fatalf("%s: %d %s", q.Action, status, body)
		}
		var e sessions.ExecutionView
		json.Unmarshal(body, &e)
		return e
	}
	wait := func(pred func(sessions.ExecutionView) bool) sessions.ExecutionView {
		t.Helper()
		var all []sessions.ExecutionView
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			_, raw := hubJSON(t, addr, "GET", "/api/hub/executions", cookie, "")
			json.Unmarshal(raw, &all)
			if len(all) > 0 {
				if pred(all[0]) {
					return all[0]
				}
				if all[0].Transfer != nil && all[0].Transfer.Phase == "failed" {
					t.Fatalf("transfer failed: %+v", all[0].Transfer)
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("execution timeout: %+v", all)
		return sessions.ExecutionView{}
	}
	post(sessions.ExecutionRequest{Action: "start", Run: sessions.RunView{ID: "real-a", DeviceID: a.ID, RuntimeID: a.RuntimeID, NativeKey: native}})
	wait(func(e sessions.ExecutionView) bool { return e.Runs[e.CurrentRun].State == sessions.RunRunning })
	// The remote terminal is a real outbound Runner -> Hub -> browser bridge.
	connect := func() *websocket.Conn {
		t.Helper()
		var c *websocket.Conn
		var err error
		for i := 0; i < 30; i++ {
			c, _, err = websocket.Dial(ctx, "ws://"+addr+"/api/hub/executions/"+executionKey+"/terminal", &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{"agentrepo_session=" + cookie}}})
			if err == nil {
				return c
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal(err)
		return nil
	}
	browser := connect()
	browser.CloseNow()
	prepare := sessions.ExecutionRequest{Action: "prepare", HandoffID: "real-handoff", TargetCWD: cwdB, Run: sessions.RunView{ID: "real-b", DeviceID: b.ID, RuntimeID: b.RuntimeID, NativeKey: native}}
	post(prepare)
	post(sessions.ExecutionRequest{Action: "queue_input", InputID: "queued-real", InputText: "queued-message\r"})

	waitExecution := func(pred func(sessions.ExecutionView) bool) sessions.ExecutionView {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		var last sessions.ExecutionView
		for time.Now().Before(deadline) {
			_, raw := hubJSON(t, addr, "GET", "/api/hub/executions", cookie, "")
			var all []sessions.ExecutionView
			json.Unmarshal(raw, &all)
			for _, e := range all {
				if e.Key != executionKey {
					continue
				}
				last = e
				if pred(e) {
					return e
				}
				if e.Transfer != nil && e.Transfer.Phase == "failed" {
					t.Fatalf("transfer failed before the verification-only stage: %+v", e.Transfer)
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("execution condition timed out: %+v", last)
		return sessions.ExecutionView{}
	}

	// Wait for the source process stop and the frozen final checkpoint, before
	// the handoff may import. Handoff readiness now needs accepted evidence for
	// the exact target runtime and registered copy, so the explicit operator
	// verification-only stage has to run inside this window. No execution
	// transition occurs while the handoff is "stopping" and no accepted evidence
	// exists, so this is a real, stable stage rather than a race.
	stopped := waitExecution(func(e sessions.ExecutionView) bool {
		if e.Transfer == nil || e.Transfer.Phase != "stopping" {
			return false
		}
		h := e.Handoffs[e.Transfer.ID]
		return e.Runs[e.Transfer.Source.ID].State == sessions.RunStopped &&
			h.Evidence != nil && h.Evidence.ManifestSHA256 != ""
	})
	// Negative side of the same gate: the handoff must stay in "stopping" (it may
	// not import) until accepted evidence backs the exact target copy.
	if h := stopped.Handoffs[stopped.Transfer.ID]; h.State != "stopping" {
		t.Fatalf("handoff became %q before the target copy was verified: %+v", h.State, h)
	}
	token := phase9RunnerToken(t, dataB)
	snap := phase9Snapshot(t, ctx, hubURL, token)
	state := phase9State(t, snap, executionKey)
	sourceRun := stopped.Transfer.Source.ID
	evidence := state.Runs[sourceRun].Evidence
	if evidence == nil || evidence.CheckpointID == "" || evidence.LegacyCursor != nil || !evidence.InputClosed ||
		evidence.ActiveProcesses == nil || *evidence.ActiveProcesses != 0 || evidence.FinalHistory != state.HistoryHead {
		t.Fatalf("source stop evidence does not name the exact frozen final head: %+v", evidence)
	}
	cp, ok := state.Checkpoints[evidence.CheckpointID]
	if !ok || cp.Archived || cp.Code == nil || cp.CoversThrough != state.HistoryHead {
		t.Fatalf("chosen checkpoint %q is not the frozen final package: %+v", evidence.CheckpointID, cp)
	}
	if evidence.FinalHistory != cp.CoversThrough {
		t.Fatalf("stop evidence final history %+v differs from chosen checkpoint %q head %+v", evidence.FinalHistory, cp.ID, cp.CoversThrough)
	}

	observer := newPhase9Observer(t)
	observer.register(t, addr, cookie, state.RepoKey, b.ID, "claude", cp.NativeCut.AdapterVersion, fakeBin)
	targetHome := phase9TransferTargetHome(dataB, prepare.Run.ID, "claude")
	stage := phase9StageRecoveryTarget(t, ctx, hubURL, hubDir, targetHome, cwdB, sourcePath, fakeBin, token, snap, state, cp)

	// The handoff target Run's copy is resolved from the registered copies by the
	// execution reducer. Repeating the same prepare request with the same
	// handoff, target and cwd is the reducer's documented idempotent path: it
	// changes no workflow phase, but it re-resolves the target Run to the exact
	// staged, registered copy before readiness is evaluated.
	post(prepare)
	refreshed := phase9Snapshot(t, ctx, hubURL, token)
	if got := phase9State(t, refreshed, executionKey).Runs[prepare.Run.ID].CopyID; got != stage.Copy.ID {
		t.Fatalf("handoff target copy = %q, want the staged registered copy %q", got, stage.Copy.ID)
	}
	task := observer.issue(t, addr, cookie, state, cp, stage)
	observer.submit(t, addr, cookie, task, phase9SyntheticObservation(task.Challenge.Binding, stage.SourceUnchanged))

	done := wait(func(e sessions.ExecutionView) bool {
		return e.Transfer != nil && e.Transfer.Phase == "complete" && len(e.Inputs) == 1 && e.Inputs[0].State == "delivered"
	})
	if done.OwnerVersion != 3 || done.CurrentRun != "real-b" {
		t.Fatalf("ownership %+v", done)
	}
	if done.Transfer != nil && done.Handoffs[done.Transfer.ID].Target.CopyID != stage.Copy.ID {
		t.Fatalf("completed handoff does not name the staged copy: %+v", done.Handoffs)
	}
	if run := done.Runs[done.CurrentRun]; run.CopyID != stage.Copy.ID || run.Home != stage.Home {
		t.Fatalf("target run %+v did not keep the exact staged copy %+v", run, stage.Copy)
	}
	if !lost.Load() {
		t.Fatal("response-loss fault was not exercised")
	}
	nativeCWD, err := filepath.EvalSymlinks(cwdB)
	if err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(done.Runs[done.CurrentRun].Home, "projects", claude.EncodeProjectDir(nativeCWD), nativeID+".jsonl")
	restored, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if json.Unmarshal(restored, &doc) != nil || doc["cwd"] != nativeCWD {
		t.Fatalf("restore %s", restored)
	}
	// The production importing preflight must skip the identical staged bytes,
	// leaving the registered physical descriptor as the exact copy the proof and
	// the activated Run name. A changed instance would mean a second write.
	instance, err := fileidentity.ID(targetPath)
	if err != nil {
		t.Fatalf("identify restored target file: %v", err)
	}
	if instance != stage.Copy.FileInstanceID {
		t.Fatalf("production restore rewrote the staged target file: instance %s != staged %s", instance, stage.Copy.FileInstanceID)
	}
	t.Logf("phase9 transfer complete at=%s copy=%s home=%s instance=%s targetCutRecords=%d",
		time.Now().UTC().Format(time.RFC3339Nano), stage.Copy.ID, stage.Copy.HomeID, instance, stage.TargetCut.Records)
	untouched, err := os.ReadFile(originalTargetPath)
	if err != nil || !bytes.Equal(untouched, originalTarget) || targetPath == originalTargetPath {
		t.Fatal("target original copy overwritten or selected")
	}
	original, _ := os.ReadFile(sourcePath)
	if string(original) != string(record) {
		t.Fatal("source bytes changed")
	}
	browser = connect()
	defer browser.CloseNow()
	readCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	var output strings.Builder
	for !strings.Contains(output.String(), "RECEIVED::queued-message") {
		kind, data, err := browser.Read(readCtx)
		if err != nil {
			t.Fatalf("terminal: %v %s", err, output.String())
		}
		if kind == websocket.MessageBinary {
			output.Write(data)
		}
	}
}
