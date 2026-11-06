//go:build windows

package app

import (
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/devices"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/sessions/lineage"
	"context"
	"encoding/json"
	"fmt"
	"github.com/coder/websocket"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestHubSelectedImportAndOfflineSourceRunnerSwitch(t *testing.T) {
	dir := t.TempDir()
	worker := filepath.Join(dir, "agentrepo.exe")
	cmd := exec.Command("go", "build", "-o", worker, "./cmd/agentrepo")
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worker %v %s", err, out)
	}
	fakeSource := filepath.Join(dir, "fake.go")
	fake := filepath.Join(dir, "fake.exe")
	code := `package main
import("fmt";"os";"strings";"bufio";"path/filepath";"encoding/json")
func main(){a:=strings.Join(os.Args[1:]," ");if strings.Contains(a,"--version"){fmt.Println("2.1.316 (Claude Code)");return};if a=="auth status"{fmt.Println("{\"loggedIn\":true,\"authMethod\":\"test\"}");return};cwd,_:=os.Getwd();home:=os.Getenv("CLAUDE_CONFIG_DIR");enc:=strings.Map(func(r rune)rune{if (r>='a'&&r<='z')||(r>='A'&&r<='Z')||(r>='0'&&r<='9'){return r};return '-'},cwd);path:=filepath.Join(home,"projects",enc,"11111111-1111-4111-8111-111111111111.jsonl");os.MkdirAll(filepath.Dir(path),0700);s:=bufio.NewScanner(os.Stdin);fmt.Println("READY");if filepath.Base(cwd)=="hub-fresh"{s.Scan()};if _,err:=os.Stat(path);err!=nil{c,_:=json.Marshal(cwd);os.WriteFile(path,[]byte("{\"type\":\"user\",\"sessionId\":\"11111111-1111-4111-8111-111111111111\",\"cwd\":"+string(c)+",\"version\":\"2.1.316\",\"message\":{\"role\":\"user\",\"content\":\"fresh history\"}}\n"),0600)};for s.Scan(){fmt.Println("ECHO:"+s.Text())}}
`
	if err := os.WriteFile(fakeSource, []byte(code), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", fake, fakeSource).CombinedOutput(); err != nil {
		t.Fatalf("fake %v %s", err, out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hubDir := t.TempDir()
	hub := start(t, ctx, Config{Kind: Hub, DataDir: hubDir, AdminPassword: hubPassword, Assets: testAssets(), RecoveryVerificationEnabled: true})
	defer func() { cancel(); hub.wait(t) }()
	addr := hub.info.Addr
	hubURL := "http://" + addr
	cookie := loginAdmin(t, addr)
	homeA, homeB := t.TempDir(), t.TempDir()
	// A real project is a Git worktree. Verified checkpoints need its code binding.
	cwd := repoFixture(t, "https://host/org/hubswitch")
	// The explicit operator stage below restores the same history at a different
	// target path, so the target native session is a genuine cross-path resume.
	cwdB := filepath.Join(t.TempDir(), "target")
	repoGit(t, filepath.Dir(cwdB), "clone", "--no-hardlinks", cwd, cwdB)
	repoGit(t, cwdB, "config", "remote.origin.url", "https://host/org/hubswitch")
	path := filepath.Join(homeA, "projects", claude.EncodeProjectDir(cwd), "11111111-1111-4111-8111-111111111111.jsonl")
	os.MkdirAll(filepath.Dir(path), 0700)
	encoded, _ := json.Marshal(cwd)
	record := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":\"11111111-1111-4111-8111-111111111111\",\"cwd\":%s,\"version\":\"2.1.316\",\"message\":{\"role\":\"user\",\"content\":\"imported\"}}\n", encoded)
	if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	stops := []context.CancelFunc{}
	runnerDataA, runnerDataB := t.TempDir(), t.TempDir()
	for _, spec := range []struct{ name, home, data string }{{"A", homeA, runnerDataA}, {"B", homeB, runnerDataB}} {
		_, raw := hubJSON(t, addr, "POST", "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"`+spec.name+`"}`)
		var pair struct{ Token string }
		json.Unmarshal(raw, &pair)
		rc, stop := context.WithCancel(context.Background())
		// Test-only fixtures: protocol flow with a simulated CLI. The production
		// recovery engine and Hub checkpoint verifier stay installed, so the final
		// package is a real partial checkpoint with a real code binding.
		p := start(t, rc, Config{Kind: Runner, DataDir: spec.data, HubURL: hubURL, PairToken: pair.Token, DeviceName: spec.name, ClaudeHome: spec.home, ClaudeBin: fake, CodexBin: filepath.Join(dir, "missing"), WorkerExecutable: worker, RefreshInterval: 100 * time.Millisecond})
		stops = append(stops, stop)
		defer func() { stop(); p.wait(t) }()
	}
	_ = stops
	var ds struct{ Devices []devices.Device }
	_, devicesRaw := hubJSON(t, addr, "GET", "/api/hub/devices", cookie, "")
	json.Unmarshal(devicesRaw, &ds)
	var targetDevice devices.Device
	for _, d := range ds.Devices {
		if d.Name == "B" {
			targetDevice = d
		}
	}
	if targetDevice.ID == "" || targetDevice.RuntimeID == "" {
		t.Fatalf("device B is not registered with a runtime: %s", devicesRaw)
	}
	wait := func(f func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if f() {
				return
			}
			time.Sleep(40 * time.Millisecond)
		}
		_, raw := hubJSON(t, addr, "GET", "/api/hub/sessions", cookie, "")
		t.Fatalf("hub session condition timed out: %s", raw)
	}
	var inv lineage.Inventory
	wait(func() bool {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/candidates", cookie, "")
		json.Unmarshal(raw, &inv)
		return len(inv.Candidates) == 1
	})
	if inv.Candidates[0].Selected {
		t.Fatal("discovery auto imported")
	}
	_, raw := hubJSON(t, addr, "GET", "/api/hub/sessions", cookie, "")
	var views []lineage.SessionView
	views = nil
	json.Unmarshal(raw, &views)
	if len(views) != 0 {
		t.Fatal("discovery created hub sessions")
	}
	c := inv.Candidates[0]
	body, _ := json.Marshal(map[string]any{"deviceId": c.DeviceID, "id": c.ID, "selected": true})
	status, raw := hubJSON(t, addr, "POST", "/api/hub/listening", cookie, string(body))
	if status != 200 {
		t.Fatalf("select %d %s", status, raw)
	}
	json.Unmarshal(raw, &c)
	get := func() lineage.SessionView {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/sessions", cookie, "")
		views = nil
		json.Unmarshal(raw, &views)
		for _, v := range views {
			if v.State.ID == c.LineageID {
				return v
			}
		}
		return lineage.SessionView{}
	}
	wait(func() bool { return get().State.HistoryHead.Records > 0 })
	command := func(id, action, device, request string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"action": action, "deviceId": device, "requestId": request})
		status, raw := hubJSON(t, addr, "POST", "/api/hub/sessions/"+id+"/commands", cookie, string(body))
		if status != 200 {
			t.Fatalf("%s %d %s", action, status, raw)
		}
	}
	command(c.LineageID, "start", c.DeviceID, "hub-run-a")
	wait(func() bool { v := get(); return v.State.Runs[v.State.CurrentRun].State == "running" })
	command(c.LineageID, "stop", "", "")
	var stopped lineage.SessionView
	wait(func() bool {
		v := get()
		run := v.State.Runs[v.State.CurrentRun]
		if run.State == "stopped" && run.Evidence != nil && run.Evidence.CheckpointID != "" {
			stopped = v
			return true
		}
		return false
	})

	// Explicit operator verification-only stage: the source process is stopped and
	// the final checkpoint is frozen, but the target Run has not started. Restore
	// the exact package at the managed target HOME a Hub start would use, register
	// the actual copy descriptor, then let the real RecoveryService issue a
	// challenge and accept a signed attestation. There is no global proof hook and
	// no fabricated accepted flag in this path.
	bToken := phase9RunnerToken(t, runnerDataB)
	snap := phase9Snapshot(t, ctx, hubURL, bToken)
	state := phase9State(t, snap, c.LineageID)
	sourceRun := stopped.State.CurrentRun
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
	// Negative side of the same gate: a frozen partial package with no accepted
	// evidence must not advertise recovery.
	if stopped.State.Recoverable || stopped.State.RecoverableCheckpoint != "" {
		t.Fatalf("a stopped partial package without accepted evidence advertised recovery: %+v", stopped.State)
	}
	observer := newPhase9Observer(t)
	observer.register(t, addr, cookie, state.RepoKey, targetDevice.ID, "claude", cp.NativeCut.AdapterVersion, fake)
	targetHome := phase9ManagedTargetHome(runnerDataB, "hub-run-b", "claude")
	stage := phase9StageRecoveryTarget(t, ctx, hubURL, hubDir, targetHome, cwdB, path, fake, bToken, snap, state, cp)
	task := observer.issue(t, addr, cookie, state, cp, stage)
	observer.submit(t, addr, cookie, task, phase9SyntheticObservation(task.Challenge.Binding, stage.SourceUnchanged))
	recoverable := phase9WaitRecoverable(t, addr, cookie, c.LineageID)
	if !recoverable.State.Recoverable || recoverable.State.RecoverableCheckpoint != cp.ID {
		t.Fatalf("accepted evidence did not name checkpoint %q: %+v", cp.ID, recoverable.State)
	}
	phase9VerifiedPackageTarget(t, recoverable, cp, stage)
	// Regression through the authenticated Hub read model: the raw checkpoint row
	// keeps its immutable "partial" label, while the accepted evidence makes the
	// derived effective label "verified" (the old derived method returned partial
	// and wrongly blocked managed restore). The app preparation hint must accept
	// this exact target runtime from the HTTP state alone.
	if rawCP := recoverable.State.Checkpoints[cp.ID]; rawCP.Recoverability != "partial" {
		t.Fatalf("raw checkpoint label = %q; the stored row must stay partial", rawCP.Recoverability)
	}
	if got := recoverable.State.Recovery[cp.ID].EffectiveRecoverability; got != "verified" {
		t.Fatalf("derived effective recoverability = %q, want verified from accepted evidence", got)
	}
	if !recoveryPreparationHint(recoverable.State, recoverable.State.Checkpoints[cp.ID], snap.Runtime) {
		t.Fatal("raw partial checkpoint plus accepted evidence must satisfy the managed-restore preparation hint")
	}

	// Runner discovery is scan-driven, so ask B to rescan its native roots
	// (including the managed target home) and confirm it reports the staged copy
	// before the source Runner goes offline and the Hub start intent is issued.
	phase9RequestScan(t, addr, cookie, targetDevice.ID)
	phase9WaitCandidate(t, addr, cookie, targetDevice.ID, stage.Copy.ID, c.LineageID)
	stops[0]()
	command(c.LineageID, "start", targetDevice.ID, "hub-run-b")
	wait(func() bool {
		v := get()
		return v.State.Runs[v.State.CurrentRun].State == "running" && v.State.Runs[v.State.CurrentRun].Runtime.DeviceID == targetDevice.ID
	})
	// The resumed native session keeps its original identity and complete history
	// at the staged cross-path target, while the source bytes stay unchanged.
	stagedPath := filepath.Join(stage.Home, "projects", claude.EncodeProjectDir(stage.CWD), "11111111-1111-4111-8111-111111111111.jsonl")
	staged, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("read staged target native session: %v", err)
	}
	var targetDoc map[string]any
	if json.Unmarshal(staged, &targetDoc) != nil || targetDoc["sessionId"] != "11111111-1111-4111-8111-111111111111" || targetDoc["cwd"] != stage.CWD {
		t.Fatalf("target native session identity/history = %s", staged)
	}
	// The resumed target keeps the exact staged physical file: the proof and the
	// live Run name one descriptor, not a second write at a different path.
	instance, err := fileidentity.ID(stagedPath)
	if err != nil {
		t.Fatalf("identify resumed target file: %v", err)
	}
	if instance != stage.Copy.FileInstanceID {
		t.Fatalf("resumed target file instance changed: %s != staged %s", instance, stage.Copy.FileInstanceID)
	}
	t.Logf("phase9 hub target resumed at=%s copy=%s home=%s instance=%s",
		time.Now().UTC().Format(time.RFC3339Nano), stage.Copy.ID, stage.Copy.HomeID, instance)
	sourceAfter, err := os.ReadFile(path)
	if err != nil || string(sourceAfter) != string(record) {
		t.Fatalf("source native bytes changed: %v", err)
	}
	// A fresh hub session must initialize without a physical copy and bind exactly once.
	status, raw = hubJSON(t, addr, "POST", "/api/hub/sessions", cookie, `{"id":"hub-fresh","title":"fresh","agent":"claude"}`)
	if status != 200 {
		t.Fatalf("create %d %s", status, raw)
	}
	command("hub-fresh", "start", targetDevice.ID, "fresh-run")
	wait(func() bool {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/sessions", cookie, "")
		views = nil
		json.Unmarshal(raw, &views)
		for _, v := range views {
			if v.State.ID == "hub-fresh" {
				return v.State.Runs[v.State.CurrentRun].State == "initializing" && v.State.Lease == nil && len(v.Copies) == 0
			}
		}
		return false
	})
	var terminal *websocket.Conn
	wait(func() bool {
		var err error
		terminal, _, err = websocket.Dial(ctx, "ws://"+addr+"/api/hub/executions/hub-fresh/terminal", &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{"agentrepo_session=" + cookie}}})
		return err == nil
	})
	defer terminal.CloseNow()
	if err := terminal.Write(ctx, websocket.MessageText, []byte(`{"type":"mode","writable":true}`)); err != nil {
		t.Fatal(err)
	}
	inputCtx, stopInput := context.WithTimeout(ctx, 5*time.Second)
	defer stopInput()
	for {
		kind, raw, err := terminal.Read(inputCtx)
		if err != nil {
			t.Fatal(err)
		}
		if kind == websocket.MessageText {
			var mode struct {
				Type     string
				Writable bool
			}
			json.Unmarshal(raw, &mode)
			if mode.Type == "mode" && mode.Writable {
				break
			}
		}
	}
	if err := terminal.Write(ctx, websocket.MessageBinary, []byte("first-input\r")); err != nil {
		t.Fatal(err)
	}

	wait(func() bool {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/sessions", cookie, "")
		views = nil
		json.Unmarshal(raw, &views)
		for _, v := range views {
			if v.State.ID == "hub-fresh" {
				return v.State.Runs[v.State.CurrentRun].State == "running" && len(v.Copies) == 1
			}
		}
		return false
	})
	command("hub-fresh", "stop", "", "")
	wait(func() bool {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/sessions", cookie, "")
		views = nil
		json.Unmarshal(raw, &views)
		for _, v := range views {
			if v.State.ID == "hub-fresh" {
				// A fresh workspace is not a Git worktree, so it has no code binding and cannot
				// reach verified. Its stop evidence and a partial checkpoint are the correct end state.
				partial := false
				for _, cp := range v.State.Checkpoints {
					if cp.Recoverability == "partial" {
						partial = true
					}
				}
				return v.State.Runs[v.State.CurrentRun].State == "stopped" && !v.State.Recoverable && partial
			}
		}
		return false
	})

}
