package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sessions "agentrepo/internal/sessions"
	terminal "agentrepo/internal/terminal"
	testsupport "agentrepo/internal/testsupport"
)

// newTestServer builds a server whose catalog knows both Agent homes, so a
// new-session request can be checked against the same launch seam as resuming.
func newTestServer(t *testing.T, codexHome, claudeHome string) (*Server, *terminal.Manager) {
	t.Helper()
	catalog := testsupport.NewCatalog([]sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
	})
	catalog.Refresh()
	return testTerminalServer(t, catalog, t.TempDir())
}

func newSessionBody(t *testing.T, agent, cwd string) string {
	t.Helper()
	data, err := json.Marshal(map[string]string{"agent": agent, "cwd": cwd})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func launchFromBody(t *testing.T, s *Server, body string) *terminal.Launch {
	t.Helper()
	w := serve(t, s, "POST", "/api/new", "127.0.0.1:7433", "", "", "application/json", body)
	if w.Code != 200 {
		t.Fatalf("POST /api/new: %d %s", w.Code, w.Body.String())
	}
	var launch terminal.Launch
	if err := json.Unmarshal(w.Body.Bytes(), &launch); err != nil {
		t.Fatalf("decode launch: %v (%s)", err, w.Body.String())
	}
	return &launch
}

// TestNewSessionUsesTheSharedLaunchPath pins the contract of POST /api/new: a
// new session is the same Manager.Launch call as resuming one, only with an
// empty native session ID, and its key is derived from (agent, normalized cwd)
// because no native ID exists yet.
func TestNewSessionUsesTheSharedLaunchPath(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	cwd := t.TempDir()
	s, manager := newTestServer(t, codexHome, claudeHome)

	var opened []string
	manager.Open = func(self, specPath string) error {
		if !samePath(self, manager.Self) {
			t.Fatalf("worker self = %q, want %q", self, manager.Self)
		}
		opened = append(opened, specPath)
		return nil
	}

	launch := launchFromBody(t, s, newSessionBody(t, "codex", cwd))
	if len(launch.ID) != 32 || launch.Created.IsZero() {
		t.Fatalf("launch identity = %+v", launch)
	}
	if launch.Agent != "codex" || launch.CWD != filepath.Clean(cwd) || launch.Status != terminal.StatusOpening {
		t.Fatalf("launch = %+v", launch)
	}
	if !strings.HasPrefix(launch.Key, "new-codex-") {
		t.Fatalf("launch key = %q, want a new-<agent>-<hash> key", launch.Key)
	}
	if len(opened) != 1 || !strings.HasSuffix(opened[0], launch.ID+".json") {
		t.Fatalf("worker spec = %v (id %s)", opened, launch.ID)
	}

	specData, err := os.ReadFile(opened[0])
	if err != nil {
		t.Fatal(err)
	}
	var spec terminal.Spec
	if err := json.Unmarshal(specData, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.SessionID != "" {
		t.Fatalf("new session must not carry a native session ID: %+v", spec)
	}
	if len(spec.Args) != 0 {
		t.Fatalf("new session must not carry resume arguments: %v", spec.Args)
	}
	if spec.Key != launch.Key || spec.Agent != "codex" || spec.CWD != launch.CWD {
		t.Fatalf("spec identity = %+v, launch = %+v", spec, launch)
	}
	if spec.Home != codexHome {
		t.Fatalf("spec home = %q, want %q", spec.Home, codexHome)
	}
	// Same Build/Resolve machinery as continue-session, never a second path.
	want, err := testsupport.BuildTerminal("codex", "", launch.CWD, codexHome, manager.Executables["codex"])
	if err != nil {
		t.Fatal(err)
	}
	if !samePath(spec.Executable, want.Executable) || spec.CWD != want.CWD || spec.Home != want.Home {
		t.Fatalf("spec %+v does not come from Build: %+v", spec, want)
	}

	// The launch is registered under the same manager and visible to /api/status.
	w := serve(t, s, "GET", "/api/status", "127.0.0.1:7433", "", "", "", "")
	if w.Code != 200 {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var status struct {
		Launches []terminal.Launch `json:"launches"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Launches) != 1 || status.Launches[0].ID != launch.ID {
		t.Fatalf("status launches = %+v", status.Launches)
	}

	// Stable per (agent, cwd), including a trailing separator spelling. Ticket
	// #12 blocks a second open while the first worker is still opening, so the
	// first launch is marked exited before checking that the same key produces a
	// fresh launch ID.
	blocked := serve(t, s, "POST", "/api/new", "127.0.0.1:7433", "", "", "application/json",
		newSessionBody(t, "codex", cwd+string(os.PathSeparator)))
	if blocked.Code != http.StatusConflict {
		t.Fatalf("duplicate new session = %d %s", blocked.Code, blocked.Body.String())
	}
	var failure map[string]any
	if err := json.Unmarshal(blocked.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if failure["launchId"] != launch.ID || failure["status"] != terminal.StatusOpening {
		t.Fatalf("duplicate new session body = %v", failure)
	}
	stateData, err := json.Marshal(terminal.State{
		ID: launch.ID, Key: launch.Key, Agent: launch.Agent, CWD: launch.CWD,
		Status: terminal.StatusExited, Created: launch.Created,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manager.Dir, "launches", launch.ID+".state"), stateData, 0o600); err != nil {
		t.Fatal(err)
	}
	again := launchFromBody(t, s, newSessionBody(t, "codex", cwd+string(os.PathSeparator)))
	if again.Key != launch.Key {
		t.Fatalf("same dir key changed: %q != %q", again.Key, launch.Key)
	}
	if again.ID == launch.ID {
		t.Fatal("each launch needs its own worker id")
	}

	otherDir := t.TempDir()
	other := launchFromBody(t, s, newSessionBody(t, "codex", otherDir))
	if other.Key == launch.Key {
		t.Fatalf("different directories share key %q", other.Key)
	}

	// The same directory under another Agent is another session.
	claude := launchFromBody(t, s, newSessionBody(t, "claude", cwd))
	if claude.Key == launch.Key {
		t.Fatalf("different agents share key %q", claude.Key)
	}
	if !strings.HasPrefix(claude.Key, "new-claude-") {
		t.Fatalf("claude key = %q", claude.Key)
	}
	if claude.Agent != "claude" {
		t.Fatalf("claude launch = %+v", claude)
	}
}

// TestContinueIsRefusedWhileNewSessionInSameDirectoryIsLive is the API-level A1
// regression: a new-session launch keyed on (agent, cwd) and a resumed session
// keyed on (agent, native ID) name different records but the same native
// session. Once the new session's transcript lands, "继续会话" must still be
// refused with the live launch ID instead of starting a second Agent.
func TestContinueIsRefusedWhileNewSessionInSameDirectoryIsLive(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	writeCodexTranscript(t, codexHome, cwd)
	s, manager := newTestServer(t, codexHome, t.TempDir())
	manager.Open = func(string, string) error { return nil }

	created := launchFromBody(t, s, newSessionBody(t, "codex", cwd))
	key := sessions.Key("codex", testID)
	blocked := serve(t, s, "POST", "/api/sessions/"+key+"/open",
		"127.0.0.1:7433", "", "same-origin", "application/json", "{}")
	if blocked.Code != http.StatusConflict {
		t.Fatalf("continue during new session = %d %s", blocked.Code, blocked.Body.String())
	}
	var failure map[string]any
	if err := json.Unmarshal(blocked.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if failure["launchId"] != created.ID {
		t.Fatalf("409 launchId = %v, want %q", failure["launchId"], created.ID)
	}
	if failure["status"] != terminal.StatusOpening {
		t.Fatalf("409 status = %v", failure["status"])
	}
	if message, _ := failure["error"].(string); !strings.Contains(message, "该目录") {
		t.Fatalf("409 error does not explain the directory: %q", message)
	}
	if states := manager.States(); len(states) != 1 {
		t.Fatalf("blocked continue created a second record: %+v", states)
	}

	// The new-session terminal exits; the native session can now be continued.
	stateData, err := json.Marshal(terminal.State{
		ID: created.ID, Key: created.Key, Agent: created.Agent, CWD: created.CWD,
		Status: terminal.StatusExited, Created: created.Created,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manager.Dir, "launches", created.ID+".state"), stateData, 0o600); err != nil {
		t.Fatal(err)
	}
	opened := serve(t, s, "POST", "/api/sessions/"+key+"/open",
		"127.0.0.1:7433", "", "same-origin", "application/json", "{}")
	if opened.Code != http.StatusOK {
		t.Fatalf("continue after the new terminal exited = %d %s", opened.Code, opened.Body.String())
	}
	var resumed terminal.Launch
	if err := json.Unmarshal(opened.Body.Bytes(), &resumed); err != nil {
		t.Fatal(err)
	}
	if resumed.ID == created.ID {
		t.Fatal("continue reused the new-session launch ID")
	}
}

// TestNewSessionAppearsInCatalogAfterNativeTranscript proves the documented
// behavior: the launch itself is not a catalog row; once the Agent writes a
// native transcript, a refresh lists it under its native key.
func TestNewSessionAppearsInCatalogAfterNativeTranscript(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	cwd := t.TempDir()
	s, manager := newTestServer(t, codexHome, claudeHome)
	manager.Open = func(string, string) error { return nil }

	launch := launchFromBody(t, s, newSessionBody(t, "codex", cwd))
	if _, ok, _ := s.directory().Get(launch.Key); ok {
		t.Fatal("a new launch must not fake a catalog row before a native transcript exists")
	}

	writeCodexTranscript(t, codexHome, cwd)
	w := serve(t, s, "POST", "/api/refresh", "127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != 200 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
	}
	listed := getSessionList(t, s)
	if len(listed.Sessions) != 1 {
		t.Fatalf("sessions = %+v", listed.Sessions)
	}
	native := listed.Sessions[0]
	if native.CWD != cwd || native.ID != testID {
		t.Fatalf("native session = %+v", native)
	}
	if native.Key == launch.Key {
		t.Fatalf("native key %q must differ from the pre-transcript launch key", native.Key)
	}
}

func TestNewSessionErrorsAreReadableAndJSON(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	liveCWD := t.TempDir()
	fileCWD := filepath.Join(t.TempDir(), "not-a-dir.txt")
	if err := os.WriteFile(fileCWD, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name        string
		body        string
		contentType string
		want        int
		wantMessage string
	}{
		{name: "empty agent", body: newSessionBody(t, "", liveCWD),
			contentType: "application/json", want: 400, wantMessage: "Agent"},
		{name: "unknown agent", body: newSessionBody(t, "gemini", liveCWD),
			contentType: "application/json", want: 400, wantMessage: "不支持的 Agent"},
		{name: "empty cwd", body: newSessionBody(t, "codex", ""),
			contentType: "application/json", want: 400, wantMessage: "工作目录"},
		{name: "relative cwd", body: newSessionBody(t, "codex", "work"),
			contentType: "application/json", want: 400, wantMessage: "绝对路径"},
		{name: "missing directory", body: newSessionBody(t, "codex", filepath.Join(t.TempDir(), "gone")),
			contentType: "application/json", want: 409, wantMessage: "不存在"},
		{name: "not a directory", body: newSessionBody(t, "codex", fileCWD),
			contentType: "application/json", want: 409, wantMessage: "不是目录"},
		{name: "invalid json", body: `{"agent":`,
			contentType: "application/json", want: 400, wantMessage: "JSON"},
		{name: "unknown field", body: `{"agent":"codex","cwd":".","extra":1}`,
			contentType: "application/json", want: 400, wantMessage: "JSON"},
		{name: "non json", body: `{}`,
			contentType: "text/plain", want: 415, wantMessage: "JSON"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, manager := newTestServer(t, codexHome, claudeHome)
			manager.Open = func(string, string) error { return nil }
			w := serve(t, s, "POST", "/api/new", "127.0.0.1:7433", "", "", c.contentType, c.body)
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, c.want, w.Body.String())
			}
			message := errorMessage(t, w.Body.Bytes())
			if message == "" || !strings.Contains(message, c.wantMessage) {
				t.Fatalf("error %q does not mention %q", message, c.wantMessage)
			}
			if states := manager.States(); len(states) != 0 {
				t.Fatalf("rejected request left launch records: %+v", states)
			}
		})
	}
}

func TestNewSessionUnconfiguredAgentAndMissingExecutable(t *testing.T) {
	codexHome := t.TempDir()
	liveCWD := t.TempDir()

	// A server that only scans Codex: Claude has no native home to inherit.
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	s, manager := testTerminalServer(t, catalog, t.TempDir())
	manager.Open = func(string, string) error { return nil }

	w := serve(t, s, "POST", "/api/new", "127.0.0.1:7433", "", "",
		"application/json", newSessionBody(t, "claude", liveCWD))
	if w.Code != 400 {
		t.Fatalf("unconfigured agent: %d %s", w.Code, w.Body.String())
	}
	if message := errorMessage(t, w.Body.Bytes()); !strings.Contains(message, "未配置") {
		t.Fatalf("unconfigured agent error = %q", message)
	}
	if states := manager.States(); len(states) != 0 {
		t.Fatalf("unconfigured agent left launch records: %+v", states)
	}

	// Reuse the installed-Agent check from ticket #8 and render it as 409.
	s, manager = newTestServer(t, codexHome, t.TempDir())
	manager.Open = func(string, string) error { return nil }
	manager.Executables["codex"] = filepath.Join(t.TempDir(), "missing-codex.exe")
	w = serve(t, s, "POST", "/api/new", "127.0.0.1:7433", "", "",
		"application/json", newSessionBody(t, "codex", liveCWD))
	if w.Code != 409 {
		t.Fatalf("missing executable: %d %s", w.Code, w.Body.String())
	}
	if message := errorMessage(t, w.Body.Bytes()); !strings.Contains(message, "可执行文件") {
		t.Fatalf("missing executable error = %q", message)
	}
	if states := manager.States(); len(states) != 0 {
		t.Fatalf("missing executable left launch records: %+v", states)
	}
}
