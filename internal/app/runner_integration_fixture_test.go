//go:build runnerintegration && (windows || linux)

package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/devices"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"

	"github.com/coder/websocket"
)

const integrationNativeID = "11111111-1111-4111-8111-111111111111"

type integrationBinaries struct{ worker, claude, codex string }

type integrationRunner struct {
	name, id, cwd, data, claudeHome, codexHome string
	cfg                                        Config
	process                                    *running
	cancel                                     context.CancelFunc
	wire                                       *runnerWire
}

type runnerIntegration struct {
	t              *testing.T
	hub            repoHub
	bins           integrationBinaries
	a, b           *integrationRunner
	agent, session string
	hubConfig      Config
	hubProcess     *running
	hubCancel      context.CancelFunc
}

func buildIntegrationBinaries(t *testing.T) integrationBinaries {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	b := integrationBinaries{filepath.Join(dir, "agentrepo"+suffix), filepath.Join(dir, "fake-claude"+suffix), filepath.Join(dir, "fake-codex"+suffix)}
	for _, v := range []struct{ out, pkg string }{{b.worker, "./cmd/agentrepo"}, {b.claude, "./tests/runner-integration/fake-agent"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		cmd := exec.CommandContext(ctx, "go", "build", "-o", v.out, v.pkg)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("build %s: %v\n%s", v.pkg, err, out)
		}
	}
	raw, err := os.ReadFile(b.claude)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(b.codex, raw, 0700); err != nil {
		t.Fatal(err)
	}
	return b
}

func newRunnerIntegration(t *testing.T, b integrationBinaries, agent string) *runnerIntegration {
	return newRunnerIntegrationMode(t, b, agent, true)
}

func newRunnerIntegrationMode(t *testing.T, b integrationBinaries, agent string, autoListen bool) *runnerIntegration {
	t.Helper()
	dir := t.TempDir()
	remote := filepath.Join(dir, "remote.git")
	repoGit(t, dir, "init", "--bare", remote)
	const remoteURL = "https://runner-integration.invalid/project"
	global := filepath.Join(dir, "gitconfig")
	repoGit(t, dir, "config", "--file", global, "url."+filepath.ToSlash(remote)+".insteadOf", remoteURL)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	cwdA := repoFixture(t, remoteURL)
	repoGit(t, cwdA, "config", "url."+filepath.ToSlash(remote)+".insteadOf", remoteURL)
	cwdB := filepath.Join(dir, "workspace-b")
	repoGit(t, dir, "clone", cwdA, cwdB)
	repoGit(t, cwdB, "remote", "set-url", "origin", remoteURL)
	repoGit(t, cwdB, "config", "url."+filepath.ToSlash(remote)+".insteadOf", remoteURL)
	f := &runnerIntegration{t: t, bins: b, agent: agent, hubConfig: Config{Kind: Hub, Port: 0, DataDir: t.TempDir(), Assets: testAssets(), AutoListen: autoListen, HubConfig: HubConfig{AdminPassword: hubPassword}}}
	f.startHub()
	t.Cleanup(f.stopHub)
	for i, cwd := range []string{cwdA, cwdB} {
		r := &integrationRunner{name: fmt.Sprintf("runner-%c", 'A'+i), cwd: cwd, data: filepath.Join(dir, fmt.Sprintf("state-%d", i)), claudeHome: filepath.Join(dir, fmt.Sprintf("claude-%d", i)), codexHome: filepath.Join(dir, fmt.Sprintf("codex-%d", i))}
		for _, p := range []string{r.claudeHome, r.codexHome} {
			if err := os.MkdirAll(p, 0700); err != nil {
				t.Fatal(err)
			}
		}
		if i == 0 {
			home := r.claudeHome
			if agent == "codex" {
				home = r.codexHome
			}
			f.fake("seed", agent, home, cwd, integrationNativeID, "initial-user-marker")
		}
		var pair devices.PairingToken
		f.api("POST", "/api/hub/devices/pairing-tokens", map[string]any{"deviceName": r.name, "allowedRepos": []string{"*"}, "confirmAllRepos": true}, &pair)
		r.wire = newRunnerWire(t, f.hub.addr)
		r.cfg = Config{Kind: Runner, DataDir: r.data, RefreshInterval: 100 * time.Millisecond, AutoListen: autoListen, AgentConfig: AgentConfig{ClaudeHome: r.claudeHome, CodexHome: r.codexHome, ClaudeBin: b.claude, CodexBin: b.codex}, RunnerConfig: RunnerConfig{HubURL: r.wire.server.URL, PairToken: pair.Token, DeviceName: r.name, WorkerExecutable: b.worker}}
		f.startRunner(r)
		t.Cleanup(func() { f.stopRunner(r) })
		f.until("device paired", func() bool {
			for _, d := range f.devices() {
				if d.Name == r.name && d.Online {
					r.id = d.ID
					return true
				}
			}
			return false
		})
		if i == 0 {
			f.a = r
		} else {
			f.b = r
		}
	}
	return f
}

func (f *runnerIntegration) startRunner(r *integrationRunner) {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.process = start(f.t, ctx, r.cfg)
}

func (f *runnerIntegration) stopRunner(r *integrationRunner) {
	if r.cancel != nil {
		r.cancel()
		r.process.wait(f.t)
		r.cancel = nil
	}
}

func (f *runnerIntegration) api(method, path string, body, out any) {
	f.t.Helper()
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, "http://"+f.hub.addr+path, strings.NewReader(string(data)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: "agentrepo_session", Value: f.hub.cookie})
	if method != "GET" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://"+f.hub.addr)
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		f.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		f.t.Fatal(err)
	}
	if response.StatusCode != 200 {
		f.t.Fatalf("%s %s: %d %s", method, path, response.StatusCode, raw)
	}
	if out != nil {
		if err = json.Unmarshal(raw, out); err != nil {
			f.t.Fatalf("decode %s: %v %s", path, err, raw)
		}
	}
}

func (f *runnerIntegration) until(name string, fn func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	raw, _ := json.Marshal(f.views())
	f.t.Fatalf("timeout: %s\nsessions=%s", name, raw)
}

func (f *runnerIntegration) devices() []devices.Device {
	var v struct {
		Devices []devices.Device `json:"devices"`
	}
	f.api("GET", "/api/hub/devices", nil, &v)
	return v.Devices
}

func (f *runnerIntegration) device(id string) devices.Device {
	for _, d := range f.devices() {
		if d.ID == id {
			return d
		}
	}
	return devices.Device{}
}

func (f *runnerIntegration) views() []lineage.SessionView {
	var v []lineage.SessionView
	f.api("GET", "/api/hub/sessions", nil, &v)
	return v
}

func (f *runnerIntegration) view(id string) lineage.SessionView {
	for _, v := range f.views() {
		if v.ID == id {
			return v
		}
	}
	return lineage.SessionView{}
}

func (f *runnerIntegration) fake(args ...string) string {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, f.bins.claude, args...).CombinedOutput()
	if err != nil {
		f.t.Fatalf("fake control: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *runnerIntegration) importA() {
	f.t.Helper()
	var candidate lineage.Listening
	f.until("A native candidate", func() bool {
		var inv lineage.Inventory
		f.api("GET", "/api/hub/candidates?deviceId="+f.a.id, nil, &inv)
		for _, c := range inv.Candidates {
			if c.Agent == f.agent {
				candidate = c
				return true
			}
		}
		return false
	})
	if candidate.Selected || len(f.views()) != 0 {
		f.t.Fatal("discovery imported session without consent")
	}
	f.api("POST", "/api/hub/listening", map[string]any{"deviceId": f.a.id, "id": candidate.ID, "selected": true}, &candidate)
	f.session = candidate.LineageID
	if f.session == "" {
		f.t.Fatal("import did not bind lineage")
	}
	f.until("imported history", func() bool { return f.view(f.session).State.HistoryHead.Records > 0 })
	f.requireMessage(f.session, "initial-user-marker")
	f.requireLease(f.session, "observed", f.a.id)
}

func (f *runnerIntegration) command(id string, body map[string]any) {
	f.t.Helper()
	f.api("POST", "/api/hub/sessions/"+id+"/commands", body, nil)
}

func (f *runnerIntegration) startSession(id string, r *integrationRunner, request string) {
	f.t.Helper()
	f.command(id, map[string]any{"action": "start", "deviceId": r.id, "requestId": request, "workspaceMode": "bound", "workspacePath": r.cwd})
	f.until("managed run "+request, func() bool {
		v := f.view(id)
		run := v.State.Runs[request]
		if run.State == "failed" || run.State == "not_started" {
			f.t.Fatalf("run failed: %+v; failure: %+v", run, run.Failure)
		}
		return run.State == "running" && v.State.Lease != nil && v.State.Lease.Mode == "managed" && v.State.Lease.Runtime.DeviceID == r.id
	})
}

func (f *runnerIntegration) requireLease(id, mode, device string) lineage.SessionView {
	f.t.Helper()
	var v lineage.SessionView
	f.until(mode+" lease on "+device, func() bool {
		v = f.view(id)
		l := v.State.Lease
		return l != nil && l.Mode == mode && l.Runtime.DeviceID == device
	})
	return v
}

func (f *runnerIntegration) waitStopped(id string) lineage.SessionView {
	f.t.Helper()
	var v lineage.SessionView
	f.until("stopped and latest checkpoint stored", func() bool {
		v = f.view(id)
		r := v.State.Runs[v.State.CurrentRun]
		cp := v.State.Checkpoints[v.State.RestorableCheckpoint]
		return r.State == "stopped" && v.State.Restorable && cp.ID != "" && cp.CoversThrough == v.State.HistoryHead
	})
	return v
}

func (f *runnerIntegration) stopSession(id string) lineage.SessionView {
	f.t.Helper()
	f.command(id, map[string]any{"action": "stop"})
	return f.waitStopped(id)
}

func (f *runnerIntegration) assertStopped(v lineage.SessionView, id string) {
	f.t.Helper()
	r := v.State.Runs[id]
	if r.State != "stopped" || r.Evidence.ActiveProcesses == nil || *r.Evidence.ActiveProcesses != 0 || r.Evidence.Supervisor == "" {
		f.t.Fatalf("missing process-tree stop evidence: %+v", r)
	}
}

func (f *runnerIntegration) copy(v lineage.SessionView, device string) lineage.Copy {
	f.t.Helper()
	for _, c := range v.Copies {
		if c.ID == v.State.DeviceCopies[device] {
			return c
		}
	}
	f.t.Fatalf("copy missing for device %s", device)
	return lineage.Copy{}
}

func (f *runnerIntegration) assertNative(v lineage.SessionView, r *integrationRunner, marker string) {
	f.t.Helper()
	c := f.copy(v, r.id)
	var adapter sessions.TranscriptAdapter
	for _, a := range r.cfg.agentCatalog().Transcripts() {
		if a.Name() == v.Agent {
			adapter = a
		}
	}
	if adapter == nil {
		f.t.Fatalf("missing adapter for %q", v.Agent)
	}
	found := false
	err := filepath.WalkDir(adapter.RootDir(c.HomeID), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(adapter.RootDir(c.HomeID), p)
		if relErr != nil {
			return relErr
		}
		if !d.IsDir() && adapter.Match(rel) {
			stat, e := d.Info()
			if e != nil {
				return e
			}
			info, _, e := adapter.Inspect(p, stat.Size())
			if e != nil {
				return e
			}
			if sessions.Key(v.Agent, info.ID) != c.NativeKey {
				return nil
			}
			raw, e := os.ReadFile(p)
			if e != nil {
				return e
			}
			if strings.Contains(string(raw), marker) {
				actual, actualErr := os.Stat(info.CWD)
				wanted, wantedErr := os.Stat(r.cwd)
				if actualErr != nil || wantedErr != nil || !os.SameFile(actual, wanted) {
					f.t.Fatalf("native cwd %q, want %q", info.CWD, r.cwd)
				}
				found = true
			}
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	if !found {
		f.t.Fatalf("native transcript on %s lacks marker %q", r.name, marker)
	}
}

func (f *runnerIntegration) input(id, text string) {
	f.terminalInput(id, text, true)
}

func (f *runnerIntegration) terminalInput(id, text string, durable bool) {
	f.t.Helper()
	before := f.view(id).State.HistoryHead
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Running confirmation and the outbound terminal bridge are separate
	// messages. A relay that closes before the mode frame carried no input, so it
	// is safe to reconnect and retry; once the text has been written, never retry.
	for {
		var conn *websocket.Conn
		var response *http.Response
		var err error
		for {
			conn, response, err = websocket.Dial(ctx, "ws://"+f.hub.addr+"/api/hub/executions/"+id+"/terminal", &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{"agentrepo_session=" + f.hub.cookie}}})
			if err == nil {
				break
			}
			var detail []byte
			if response != nil && response.Body != nil {
				detail, _ = io.ReadAll(io.LimitReader(response.Body, 4096))
				response.Body.Close()
			}
			if ctx.Err() != nil || response == nil || response.StatusCode != http.StatusConflict {
				f.t.Fatalf("terminal readiness: %v %s", err, detail)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"mode","writable":true}`)); err != nil {
			conn.CloseNow()
			f.t.Fatal(err)
		}
		sent := false
		retry := false
		acked := false
		var output strings.Builder
		for {
			kind, raw, e := conn.Read(ctx)
			if e != nil {
				conn.CloseNow()
				if sent && text == "FAKE_EXIT" && ctx.Err() == nil {
					// The fake Agent exits on this line; the relay may close before
					// its echo frame is delivered. The durable history check below
					// proves the input was accepted, so the missing echo is benign.
					acked = true
					break
				}
				if !sent && ctx.Err() == nil {
					retry = true
					break
				}
				f.t.Fatalf("terminal %s: %v; output=%s", text, e, output.String())
			}
			if kind == websocket.MessageText {
				var m struct {
					Type     string
					Writable bool
				}
				_ = json.Unmarshal(raw, &m)
				if m.Type == "mode" && m.Writable && !sent {
					if e = conn.Write(ctx, websocket.MessageBinary, []byte(text+"\r")); e != nil {
						f.t.Fatal(e)
					}
					sent = true
				}
			} else {
				output.Write(raw)
			}
			if strings.Contains(output.String(), "FAKE_ACK:"+text) {
				acked = true
				break
			}
		}
		conn.CloseNow()
		if acked {
			break
		}
		if retry {
			time.Sleep(100 * time.Millisecond)
			continue
		}
	}
	if durable {
		f.until("input history durable", func() bool { return f.view(id).State.HistoryHead.Records > before.Records })
		f.requireMessage(id, text)
	}
}

func (f *runnerIntegration) messages(id string) []sessions.Message {
	f.t.Helper()
	var result []sessions.Message
	var after int64
	for {
		var page lineage.HistoryPage
		f.api("GET", fmt.Sprintf("/api/hub/protocol/lineages/%s/history?after=%d", id, after), nil, &page)
		for _, line := range page.Lines {
			var record lineage.Record
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				f.t.Fatal(err)
			}
			result = append(result, record.Messages...)
		}
		if page.Through.Records >= page.Head.Records {
			return result
		}
		if page.Through.Records <= after {
			f.t.Fatal("history cursor made no progress")
		}
		after = page.Through.Records
	}
}

func (f *runnerIntegration) requireMessage(id, text string) {
	f.t.Helper()
	count := 0
	for _, m := range f.messages(id) {
		if m.Role == "user" && m.Text == text {
			count++
		}
	}
	if count != 1 {
		f.t.Fatalf("Hub history has %d copies of user message %q, want exactly one", count, text)
	}
}

func (f *runnerIntegration) protocol(r *integrationRunner, q lineage.Request) (int, []byte) {
	f.t.Helper()
	identity, err := runner.Load(r.data)
	if err != nil {
		f.t.Fatal(err)
	}
	raw, _ := json.Marshal(q)
	req, _ := http.NewRequest("POST", "http://"+f.hub.addr+"/api/hub/protocol/actions", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+identity.Token)
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return res.StatusCode, body
}

// An independently launched fake represents the user's unmanaged native CLI.
func (f *runnerIntegration) userAgent(r *integrationRunner, home string) (func(string), func()) {
	f.t.Helper()
	cmd := exec.Command(f.bins.claude, "--resume", integrationNativeID)
	cmd.Dir = r.cwd
	cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+home)
	in, err := cmd.StdinPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	lines := make(chan string, 20)
	go func() {
		defer close(lines)
		s := bufio.NewScanner(out)
		for s.Scan() {
			lines <- s.Text()
		}
	}()
	wait := func(want string) {
		f.t.Helper()
		select {
		case got := <-lines:
			if got != want {
				f.t.Fatalf("user Agent: got %q want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			f.t.Fatal("user Agent did not respond")
		}
	}
	wait("FAKE_READY:" + integrationNativeID)
	closed := false
	closeAgent := func() {
		if !closed {
			closed = true
			_ = in.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	f.t.Cleanup(closeAgent)
	return func(text string) {
		f.t.Helper()
		if _, err := fmt.Fprintln(in, text); err != nil {
			f.t.Fatal(err)
		}
		wait("FAKE_ACK:" + text)
	}, closeAgent
}

func (f *runnerIntegration) starts(home string) int {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, "fake-starts.jsonl"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return len(strings.FieldsFunc(strings.TrimSpace(string(raw)), func(r rune) bool { return r == '\n' }))
}

func (f *runnerIntegration) receipt(r *integrationRunner, run string) runner.ProtocolReceipt {
	f.t.Helper()
	paths, err := filepath.Glob(filepath.Join(r.data, "runner", "protocol-runs", "*.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			f.t.Fatal(err)
		}
		var v runner.ProtocolReceipt
		if json.Unmarshal(raw, &v) == nil && v.Run.ID == run {
			return v
		}
	}
	f.t.Fatalf("missing durable receipt %s", run)
	return runner.ProtocolReceipt{}
}

func (f *runnerIntegration) execution() sessions.ExecutionView {
	f.t.Helper()
	var all []sessions.ExecutionView
	f.api("GET", "/api/hub/executions", nil, &all)
	for _, e := range all {
		if e.Key == f.session {
			return e
		}
	}
	f.t.Fatal("execution missing")
	return sessions.ExecutionView{}
}

func (f *runnerIntegration) inputAttempts(home, text string) int {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, "fake-inputs.jsonl"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		f.t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var v struct{ Text string }
		if json.Unmarshal([]byte(line), &v) != nil {
			f.t.Fatal("bad input journal")
		}
		if v.Text == text {
			n++
		}
	}
	return n
}

func (f *runnerIntegration) startHub() {
	ctx, cancel := context.WithCancel(context.Background())
	f.hubCancel = cancel
	f.hubProcess = start(f.t, ctx, f.hubConfig)
	f.hub = repoHub{addr: f.hubProcess.info.Addr, cookie: loginAdmin(f.t, f.hubProcess.info.Addr)}
}

func (f *runnerIntegration) stopHub() {
	if f.hubCancel != nil {
		f.hubCancel()
		f.hubProcess.wait(f.t)
		f.hubCancel = nil
	}
}

func (f *runnerIntegration) restartHub() {
	f.stopHub()
	f.startHub()
	for _, r := range []*integrationRunner{f.a, f.b} {
		r.wire.retarget(f.hub.addr)
	}
	f.until("both Runners reconnected to restarted Hub", func() bool { return f.device(f.a.id).Online && f.device(f.b.id).Online })
}
