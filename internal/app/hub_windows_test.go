//go:build windows

package app

import (
	"agentrepo/internal/agents/claude"
	agentcommand "agentrepo/internal/agents/command"
	"agentrepo/internal/devices"
	"agentrepo/internal/sessions/lineage"
	"context"
	"encoding/json"
	"fmt"
	"github.com/coder/websocket"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHubSelectedImportAndOfflineSourceRunnerSwitch(t *testing.T) { testOfflineSwitch(t, false) }
func TestHubWorkspaceCheckpointOfflineSwitch(t *testing.T)           { testOfflineSwitch(t, true) }
func TestHubWorkspaceMergeConflictStartsThenSwitchesWorktree(t *testing.T) {
	testOfflineSwitch(t, true, true)
}

// Opt-in uses an installed Claude CLI and the caller's configured environment;
// it never stores credentials or substitutes a synthetic recovery verifier.
func TestRealClaudeWorkspaceMerge(t *testing.T) {
	if os.Getenv("AGENTREPO_REAL_CLAUDE") == "" {
		t.Skip("set AGENTREPO_REAL_CLAUDE to opt into real CLI acceptance")
	}
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict=%v", conflict), func(t *testing.T) { testOfflineSwitch(t, true, conflict) })
	}
	t.Run("resolve-without-commit", func(t *testing.T) { testOfflineSwitch(t, true, true, true) })
}

func testOfflineSwitch(t *testing.T, workspace bool, conflicts ...bool) {
	conflict := len(conflicts) > 0 && conflicts[0]
	resolve := len(conflicts) > 1 && conflicts[1]
	real := strings.Contains(t.Name(), "RealClaude")
	if !real {
		installSyntheticVerifier(t)
	}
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
	if real {
		fake = os.Getenv("AGENTREPO_REAL_CLAUDE")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := start(t, ctx, Config{Kind: Hub, DataDir: t.TempDir(), Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword}})
	defer func() { cancel(); hub.wait(t) }()
	addr := hub.info.Addr
	cookie := loginAdmin(t, addr)
	homeA, homeB := t.TempDir(), t.TempDir()
	cwd := makeGitRepo(t)
	targetRepo := ""
	if workspace {
		remote := filepath.Join(dir, "remote.git")
		repoGit(t, dir, "init", "--bare", remote)
		const url = "https://example.invalid/Checkpoints"
		globalConfig := filepath.Join(dir, "gitconfig")
		repoGit(t, dir, "config", "--file", globalConfig, "url."+filepath.ToSlash(remote)+".insteadOf", url)
		t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
		cwd = repoFixture(t, url)
		repoGit(t, cwd, "config", "url."+filepath.ToSlash(remote)+".insteadOf", url)
		targetRepo = filepath.Join(dir, "target")
		repoGit(t, dir, "clone", cwd, targetRepo)
		repoGit(t, targetRepo, "remote", "set-url", "origin", url)
		repoGit(t, targetRepo, "config", "url."+filepath.ToSlash(remote)+".insteadOf", url)
		if conflict {
			repoGit(t, targetRepo, "config", "user.name", "test")
			repoGit(t, targetRepo, "config", "user.email", "test@example.invalid")
			if err := os.WriteFile(filepath.Join(targetRepo, "wip.txt"), []byte("target edits"), 0600); err != nil {
				t.Fatal(err)
			}
			repoGit(t, targetRepo, "add", ".")
			repoGit(t, targetRepo, "commit", "-m", "target diverged")
		}
		if err := os.WriteFile(filepath.Join(cwd, "wip.txt"), []byte("source only"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(homeA, "projects", claude.EncodeProjectDir(cwd), "11111111-1111-4111-8111-111111111111.jsonl")
	os.MkdirAll(filepath.Dir(path), 0700)
	encoded, _ := json.Marshal(cwd)
	record := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":\"11111111-1111-4111-8111-111111111111\",\"cwd\":%s,\"version\":\"2.1.316\",\"message\":{\"role\":\"user\",\"content\":\"imported\"}}\n", encoded)
	if workspace {
		record += fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":\"11111111-1111-4111-8111-111111111111\",\"cwd\":%s,\"version\":\"2.1.316\",\"message\":{\"role\":\"assistant\",\"stop_reason\":\"end_turn\",\"content\":\"done\"}}\n", encoded)
	}
	if real {
		seedCtx, seedCancel := context.WithTimeout(ctx, 90*time.Second)
		defer seedCancel()
		seed := exec.CommandContext(seedCtx, fake, "--print", "--session-id", "11111111-1111-4111-8111-111111111111", "Reply exactly workspace-test-ready. Do not use tools.")
		seed.Dir = cwd
		seed.Env = agentcommand.Environment("claude", homeA, os.Environ())
		if _, err := seed.Output(); err != nil {
			t.Fatalf("real Claude seed failed: %v", err)
		}
	} else if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	stops := []context.CancelFunc{}
	for _, spec := range []struct{ name, home string }{{"A", homeA}, {"B", homeB}} {
		_, raw := hubJSON(t, addr, "POST", "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"`+spec.name+`"}`)
		var pair struct{ Token string }
		json.Unmarshal(raw, &pair)
		rc, stop := context.WithCancel(context.Background())
		var interval time.Duration
		if workspace && spec.name == "A" && !real {
			interval = 3 * time.Second
		}
		runnerConfig := Config{Kind: Runner, DataDir: t.TempDir(), RefreshInterval: 100 * time.Millisecond, AgentConfig: AgentConfig{ClaudeHome: spec.home, ClaudeBin: fake, CodexBin: filepath.Join(dir, "missing")}, RunnerConfig: RunnerConfig{CheckpointInterval: interval, HubURL: "http://" + addr, PairToken: pair.Token, DeviceName: spec.name, WorkerExecutable: worker, stateEngine: testVerifiedEngine(), resumeProbe: testVerifier{}}}
		if real {
			runnerConfig.stateEngine = nil
			runnerConfig.resumeProbe = nil
		}
		p := start(t, rc, runnerConfig)
		stops = append(stops, stop)
		defer func() { stop(); p.wait(t) }()
	}
	_ = stops
	wait := func(f func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		if real {
			deadline = time.Now().Add(60 * time.Second)
		}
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
		params := map[string]any{"action": action, "deviceId": device, "requestId": request}
		if workspace && action == "start" {
			params["workspaceMode"] = "bound"
		}
		if request == "hub-worktree-b" {
			params["workspaceMode"] = "worktree"
			params["sourceRunId"] = "hub-run-b"
		}
		if request == "hub-run-b" && workspace {
			params["workspacePath"] = targetRepo
		}
		if request == "hub-auto-b" {
			params["createWorkspace"] = true
		}
		body, _ := json.Marshal(params)
		status, raw := hubJSON(t, addr, "POST", "/api/hub/sessions/"+id+"/commands", cookie, string(body))
		if status != 200 {
			t.Fatalf("%s %d %s", action, status, raw)
		}
	}
	command(c.LineageID, "start", c.DeviceID, "hub-run-a")
	wait(func() bool { v := get(); return v.State.Runs[v.State.CurrentRun].State == "running" })
	if workspace && !real {
		command(c.LineageID, "checkpoint", "", "save-wip")
		wait(func() bool {
			st := get().State
			return st.CheckpointRequest == nil && st.Checkpoints[st.RecoverableCheckpoint].Workspace != nil
		})
	}
	if workspace {
		st := get().State
		saved := st.RecoverableCheckpoint
		if err := os.WriteFile(filepath.Join(cwd, "wip.txt"), []byte("background edit"), 0600); err != nil {
			t.Fatal(err)
		}
		if !real {
			wait(func() bool {
				st := get().State
				cp := st.Checkpoints[st.RecoverableCheckpoint]
				return cp.Workspace != nil && st.RecoverableCheckpoint != saved && cp.Workspace.Commit != st.Checkpoints[saved].Workspace.Commit
			})
		}
	}
	command(c.LineageID, "stop", "", "")
	wait(func() bool {
		v := get()
		return v.State.Runs[v.State.CurrentRun].State == "stopped" && v.State.Recoverable
	})
	stops[0]()
	var ds struct{ Devices []devices.Device }
	_, raw = hubJSON(t, addr, "GET", "/api/hub/devices", cookie, "")
	json.Unmarshal(raw, &ds)
	target := ""
	for _, d := range ds.Devices {
		if d.Name == "B" {
			target = d.ID
		}
	}
	command(c.LineageID, "start", target, "hub-run-b")
	wait(func() bool {
		v := get()
		return v.State.Runs[v.State.CurrentRun].State == "running" && v.State.Runs[v.State.CurrentRun].Runtime.DeviceID == target
	})
	if workspace {
		st := get().State
		w := st.Runs[st.CurrentRun].Worktree
		if conflict {
			r := st.Runs[st.CurrentRun]
			if r.Integration == nil || r.Integration.Status != "conflict" || r.State != "running" {
				t.Fatalf("conflict must not block startup: %+v", r)
			}
			if !real {
				// Advance native history while the real Git index is still
				// unmerged. The stopped checkpoint must cover this newer head.
				oldRecords := st.HistoryHead.Records
				var copyHome string
				for _, copy := range get().Copies {
					if copy.ID == st.DeviceCopies[target] {
						copyHome = copy.HomeID
					}
				}
				file := filepath.Join(copyHome, "projects", claude.EncodeProjectDir(targetRepo), "11111111-1111-4111-8111-111111111111.jsonl")
				stream, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				cwdJSON, _ := json.Marshal(targetRepo)
				_, err = fmt.Fprintf(stream, "{\"type\":\"user\",\"sessionId\":\"11111111-1111-4111-8111-111111111111\",\"cwd\":%s,\"version\":\"2.1.316\",\"message\":{\"role\":\"user\",\"content\":\"continue with conflict present\"}}\n", cwdJSON)
				stream.Close()
				if err != nil {
					t.Fatal(err)
				}
				wait(func() bool { return get().State.HistoryHead.Records > oldRecords })
			}
			command(c.LineageID, "stop", "", "")
			wait(func() bool {
				state := get().State
				return state.Runs["hub-run-b"].State == "stopped" && state.Recoverable
			})
			if real && resolve {
				var nativeHome string
				current := get()
				for _, copy := range current.Copies {
					if copy.ID == current.State.DeviceCopies[target] {
						nativeHome = copy.HomeID
					}
				}
				resolveCtx, finish := context.WithTimeout(ctx, 120*time.Second)
				defer finish()
				cli := exec.CommandContext(resolveCtx, fake, "--print", "--resume", "11111111-1111-4111-8111-111111111111", "--dangerously-skip-permissions", "This is an isolated integration test repository. Resolve the conflict in wip.txt by writing exactly resolved by Claude followed by a newline. Use a file editing tool. Do not run git add or git commit. Then reply done.")
				cli.Dir = targetRepo
				cli.Env = agentcommand.Environment("claude", nativeHome, os.Environ())
				if _, err := cli.Output(); err != nil {
					t.Fatalf("real Claude conflict resolution failed: %v", err)
				}
				got, err := os.ReadFile(filepath.Join(targetRepo, "wip.txt"))
				if err != nil || strings.TrimSpace(string(got)) != "resolved by Claude" {
					t.Fatal("real Claude did not resolve the test file", err)
				}
				if repoGit(t, targetRepo, "diff", "--name-only", "--diff-filter=U") == "" {
					t.Fatal("fixture unexpectedly committed or cleared unmerged index")
				}
				command(c.LineageID, "start", target, "hub-resolve-b")
				wait(func() bool { return get().State.Runs["hub-resolve-b"].State == "running" })
				command(c.LineageID, "stop", "", "")
				wait(func() bool { return get().State.Runs["hub-resolve-b"].State == "stopped" })
				return
			}
			command(c.LineageID, "start", target, "hub-worktree-b")
			wait(func() bool { return get().State.Runs["hub-worktree-b"].State == "running" })
			fresh := get().State.Runs["hub-worktree-b"]
			if fresh.Worktree == nil || fresh.Worktree.Path == targetRepo {
				t.Fatalf("not switched: %+v", fresh)
			}
			if b, err := os.ReadFile(filepath.Join(targetRepo, "wip.txt")); err != nil || string(b) != "target edits" {
				t.Fatalf("original work lost: %q %v", b, err)
			}
			if b, err := os.ReadFile(filepath.Join(fresh.Worktree.Path, "wip.txt")); err != nil || string(b) != "background edit" {
				t.Fatalf("wrong source: %q %v", b, err)
			}
			command(c.LineageID, "stop", "", "")
			wait(func() bool { return get().State.Runs["hub-worktree-b"].State == "stopped" })
			return
		}
		if st.DeviceWorkspaces[target] != targetRepo {
			t.Fatalf("target workspace = %q", st.DeviceWorkspaces[target])
		}
		if w == nil {
			t.Fatal("missing bound workspace")
		}
		if w.Path != targetRepo {
			t.Fatal("session did not run in selected repository")
		}
		b, err := os.ReadFile(filepath.Join(w.Path, "wip.txt"))
		if err != nil || string(b) != "background edit" {
			t.Fatal("WIP missing", err)
		}
		b, err = os.ReadFile(filepath.Join(targetRepo, "tracked.txt"))
		if err != nil || string(b) != "initial\n" {
			t.Fatal("target contents incorrect", err)
		}
		command(c.LineageID, "stop", "", "")
		wait(func() bool { st := get().State; return st.Runs[st.CurrentRun].State == "stopped" })
		var boundHome string
		for _, c := range get().Copies {
			if c.ID == st.DeviceCopies[target] {
				boundHome = c.HomeID
			}
		}
		if boundHome == "" {
			t.Fatal("native home not bound")
		}
		for _, request := range []string{"hub-auto-b", "hub-reuse-b"} {
			previous := get().State.DeviceWorkspaces[target]
			command(c.LineageID, "start", target, request)
			wait(func() bool { return get().State.Runs[request].State == "running" })
			st := get().State
			var currentHome string
			for _, c := range get().Copies {
				if c.ID == st.DeviceCopies[target] {
					currentHome = c.HomeID
				}
			}
			if currentHome != boundHome {
				t.Fatalf("native home changed: %q -> %q", boundHome, currentHome)
			}
			path := st.DeviceWorkspaces[target]
			if path == "" || path == targetRepo || st.DeviceWorkspaces[c.DeviceID] != cwd || (request == "hub-reuse-b" && path != previous) {
				t.Fatalf("unexpected workspace bindings: %v", st.DeviceWorkspaces)
			}
			w := st.Runs[request].Worktree
			if request != "hub-reuse-b" && (w == nil || w.RepositoryPath != path || w.Path != path) {
				t.Fatal("restored from wrong repository")
			}
			content, err := os.ReadFile(filepath.Join(path, "wip.txt"))
			if err != nil || string(content) != "background edit" {
				t.Fatal("auto restore lost WIP", err)
			}
			command(c.LineageID, "stop", "", "")
			wait(func() bool { return get().State.Runs[request].State == "stopped" })
		}
		return
	}
	// A fresh hub session must initialize without a physical copy and bind exactly once.
	status, raw = hubJSON(t, addr, "POST", "/api/hub/sessions", cookie, `{"id":"hub-fresh","title":"fresh","agent":"claude"}`)
	if status != 200 {
		t.Fatalf("create %d %s", status, raw)
	}
	command("hub-fresh", "start", target, "fresh-run")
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
				// A fresh workspace has partial evidence. It is eligible for an attempt,
				// whose code requirements are checked by the target Runner.
				partial := false
				for _, cp := range v.State.Checkpoints {
					if cp.Recoverability == "partial" {
						partial = true
					}
				}
				return v.State.Runs[v.State.CurrentRun].State == "stopped" && v.State.Recoverable && partial
			}
		}
		return false
	})

}
