package httpapi

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/sessions"
	sessionfs "agentrepo/internal/storage/sessionfs"
	terminal "agentrepo/internal/terminal"
	"agentrepo/internal/testsupport"
	"agentrepo/internal/testsupport/legacyjson"
)

func testTerminalServer(t *testing.T, catalog *sessionfs.Catalog, dataDir string) (*Server, *terminal.Manager) {
	t.Helper()
	manager, err := testsupport.NewTerminal(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	manager.Executables["codex"] = selfPath(t)
	manager.Executables["claude"] = selfPath(t)
	var assets fs.FS = fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>AgentRepo</title>")},
	}
	return &Server{Sessions: legacyjson.Legacy{Adapters: agentcatalog.Default().Transcripts(), Catalog: catalog}, Terminal: manager, Assets: assets, AllowedHosts: Hosts("7433")}, manager
}

func selfPath(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return self
}

func TestOpenSessionLaunchesWorkerAndExposesStatus(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	writeCodexTranscript(t, codexHome, cwd)
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	dataDir := t.TempDir()
	s, manager := testTerminalServer(t, catalog, dataDir)
	var openedSpec string
	manager.Open = func(self, specPath string) error {
		if !samePath(self, manager.Self) {
			t.Fatalf("worker self = %q, want %q", self, manager.Self)
		}
		openedSpec = specPath
		return nil
	}

	key := sessions.Key("codex", testID)
	w := serve(t, s, "POST", "/api/sessions/"+key+"/open", "127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != 200 {
		t.Fatalf("open: %d %s", w.Code, w.Body.String())
	}
	var launch terminal.Launch
	if err := json.Unmarshal(w.Body.Bytes(), &launch); err != nil {
		t.Fatal(err)
	}
	if launch.Key != key || launch.Agent != "codex" || launch.CWD != cwd || launch.Status != terminal.StatusOpening {
		t.Fatalf("launch = %+v", launch)
	}
	if len(launch.ID) != 32 {
		t.Fatalf("launch id = %q", launch.ID)
	}
	if launch.Created.IsZero() {
		t.Fatal("created timestamp missing")
	}
	if !strings.HasSuffix(openedSpec, launch.ID+".json") {
		t.Fatalf("worker spec = %q (id %s)", openedSpec, launch.ID)
	}

	specData, err := os.ReadFile(openedSpec)
	if err != nil {
		t.Fatal(err)
	}
	var spec terminal.Spec
	if err := json.Unmarshal(specData, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.SessionID != testID || spec.CWD != cwd || spec.Home != codexHome {
		t.Fatalf("spec = %+v", spec)
	}
	if len(spec.Args) != 2 || spec.Args[0] != "resume" || spec.Args[1] != testID {
		t.Fatalf("resume args = %v", spec.Args)
	}
	for _, arg := range spec.Args {
		if strings.Contains(arg, "--") {
			t.Fatalf("resume args may not carry bypass flags: %v", spec.Args)
		}
	}

	// The worker writes <id>.state; the status endpoint must surface it.
	state := terminal.State{
		ID: launch.ID, Key: key, Agent: "codex", CWD: cwd,
		Status: terminal.StatusFailed, Error: "原生终端启动失败：测试", Created: launch.Created,
	}
	stateData, _ := json.Marshal(state)
	if err := os.WriteFile(strings.TrimSuffix(openedSpec, ".json")+".state", stateData, 0o600); err != nil {
		t.Fatal(err)
	}

	w = serve(t, s, "GET", "/api/status", "127.0.0.1:7433", "", "", "", "")
	if w.Code != 200 {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var status struct {
		Roots []struct {
			Agent string `json:"agent"`
			Home  string `json:"home"`
		} `json:"roots"`
		Launches      []terminal.Launch `json:"launches"`
		Time          time.Time         `json:"time"`
		TerminalScope string            `json:"terminalScope"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Roots) != 1 || status.Roots[0].Agent != "codex" || status.Roots[0].Home != codexHome {
		t.Fatalf("roots = %+v", status.Roots)
	}
	if len(status.Launches) != 1 || status.Launches[0].Status != terminal.StatusFailed ||
		status.Launches[0].Error != "原生终端启动失败：测试" {
		t.Fatalf("launches = %+v", status.Launches)
	}
	if status.Time.IsZero() || status.TerminalScope == "" {
		t.Fatalf("status = %+v", status)
	}
}

func TestOpenSessionErrorsAreReadableAndJSON(t *testing.T) {
	codexHome := t.TempDir()
	liveCWD := t.TempDir()
	writeCodexTranscript(t, codexHome, liveCWD)
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	dataDir := t.TempDir()
	s, manager := testTerminalServer(t, catalog, dataDir)
	manager.Open = func(string, string) error { return nil }

	unknown := serve(t, s, "POST", "/api/sessions/"+strings.Repeat("f", 32)+"/open",
		"127.0.0.1:7433", "", "", "application/json", "{}")
	if unknown.Code != 409 {
		t.Fatalf("unknown session: %d %s", unknown.Code, unknown.Body.String())
	}
	if msg := errorMessage(t, unknown.Body.Bytes()); !strings.Contains(msg, "会话不存在") {
		t.Fatalf("unknown session error = %q", msg)
	}

	key := sessions.Key("codex", testID)

	manager.Executables["codex"] = filepath.Join(t.TempDir(), "missing-codex.exe")
	w := serve(t, s, "POST", "/api/sessions/"+key+"/open",
		"127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != 409 {
		t.Fatalf("missing executable: %d %s", w.Code, w.Body.String())
	}
	if msg := errorMessage(t, w.Body.Bytes()); !strings.Contains(msg, "可执行文件") {
		t.Fatalf("missing executable error = %q", msg)
	}
	manager.Executables["codex"] = selfPath(t)

	// Delete the native cwd after the scan: resuming must fail with a readable
	// message rather than opening a terminal in the wrong place.
	if err := os.RemoveAll(liveCWD); err != nil {
		t.Fatal(err)
	}
	w = serve(t, s, "POST", "/api/sessions/"+key+"/open",
		"127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != 409 {
		t.Fatalf("missing cwd: %d %s", w.Code, w.Body.String())
	}
	if msg := errorMessage(t, w.Body.Bytes()); !strings.Contains(msg, "工作目录") {
		t.Fatalf("missing cwd error = %q", msg)
	}
}

func TestOpenSessionRequiresJSON(t *testing.T) {
	codexHome := t.TempDir()
	writeCodexTranscript(t, codexHome, t.TempDir())
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	s, _ := testTerminalServer(t, catalog, t.TempDir())
	key := sessions.Key("codex", testID)
	w := serve(t, s, "POST", "/api/sessions/"+key+"/open", "127.0.0.1:7433", "", "", "text/plain", "{}")
	if w.Code != 415 {
		t.Fatalf("status = %d, want 415", w.Code)
	}
	if msg := errorMessage(t, w.Body.Bytes()); msg == "" {
		t.Fatal("415 response must use the shared JSON error shape")
	}
}

func errorMessage(t *testing.T, body []byte) string {
	t.Helper()
	var failure map[string]string
	if err := json.Unmarshal(body, &failure); err != nil {
		t.Fatalf("error body is not JSON: %q (%v)", body, err)
	}
	return failure["error"]
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}
