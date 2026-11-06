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
	"agentrepo/internal/sessions"
	"github.com/coder/websocket"
)

func TestRealRunnersRestoreAcrossPathsAndDeliverQueuedInput(t *testing.T) {
	installSyntheticVerifier(t)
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
	homeA, homeB := t.TempDir(), t.TempDir()
	sourcePath := filepath.Join(homeA, "projects", claude.EncodeProjectDir(cwdA), nativeID+".jsonl")
	os.MkdirAll(filepath.Dir(sourcePath), 0700)
	encoded, _ := json.Marshal(cwdA)
	record := []byte(`{"type":"user","sessionId":"` + nativeID + `","cwd":` + string(encoded) + `,"version":"2.1.316","message":{"role":"user","content":"source history"}}` + "\n")
	if err := os.WriteFile(sourcePath, record, 0600); err != nil {
		t.Fatal(err)
	}
	// A pre-existing copy with the same native UUID must remain untouched.
	originalTargetPath := filepath.Join(homeB, "projects", claude.EncodeProjectDir(cwdB), nativeID+".jsonl")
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
	hub := start(t, ctx, Config{Kind: Hub, Port: 0, DataDir: t.TempDir(), Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword}})
	defer func() { cancel(); hub.wait(t) }()
	addr := hub.info.Addr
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
	for _, spec := range []struct{ name, home string }{{"A", homeA}, {"B", homeB}} {
		_, raw := hubJSON(t, addr, "POST", "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"`+spec.name+`"}`)
		var pairing struct{ Token string }
		json.Unmarshal(raw, &pairing)
		interval := 100 * time.Millisecond
		hubURL := faultProxy.URL
		if spec.name == "A" {
			// Leave enough time for the terminal relay to disconnect and retry
			// before the source observes stopping on its control poll.
			interval = 5 * time.Second
			hubURL = "http://" + addr
		}
		runnerCtx, stop := context.WithCancel(context.Background())
		// Test-only fixtures: protocol flow with a simulated CLI, not real resume evidence.
		p := start(t, runnerCtx, Config{Kind: Runner, DataDir: t.TempDir(), RefreshInterval: interval, AgentConfig: AgentConfig{ClaudeHome: spec.home, ClaudeBin: fakeBin, CodexBin: filepath.Join(dir, "missing")}, RunnerConfig: RunnerConfig{HubURL: hubURL, PairToken: pairing.Token, DeviceName: spec.name, WorkerExecutable: workerBin, stateEngine: testVerifiedEngine(), resumeProbe: testVerifier{}}})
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
	post := func(q sessions.ExecutionRequest) sessions.ExecutionView {
		t.Helper()
		raw, _ := json.Marshal(q)
		status, body := hubJSON(t, addr, "POST", "/api/hub/executions/platform-claude-"+nativeID, cookie, string(raw))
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
			c, _, err = websocket.Dial(ctx, "ws://"+addr+"/api/hub/executions/platform-claude-"+nativeID+"/terminal", &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{"agentrepo_session=" + cookie}}})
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
	post(sessions.ExecutionRequest{Action: "prepare", HandoffID: "real-handoff", TargetCWD: cwdB, Run: sessions.RunView{ID: "real-b", DeviceID: b.ID, RuntimeID: b.RuntimeID, NativeKey: native}})
	post(sessions.ExecutionRequest{Action: "queue_input", InputID: "queued-real", InputText: "queued-message\r"})
	done := wait(func(e sessions.ExecutionView) bool {
		return e.Transfer != nil && e.Transfer.Phase == "complete" && len(e.Inputs) == 1 && e.Inputs[0].State == "delivered"
	})
	if done.OwnerVersion != 3 || done.CurrentRun != "real-b" {
		t.Fatalf("ownership %+v", done)
	}
	if !lost.Load() {
		t.Fatal("response-loss fault was not exercised")
	}
	targetPath := filepath.Join(done.Runs[done.CurrentRun].Home, "projects", claude.EncodeProjectDir(cwdB), nativeID+".jsonl")
	restored, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if json.Unmarshal(restored, &doc) != nil || doc["cwd"] != cwdB {
		t.Fatalf("restore %s", restored)
	}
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
