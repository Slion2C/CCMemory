package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sessions "agentrepo/internal/sessions"
	terminal "agentrepo/internal/terminal"
)

// fakeTerminal is the launch registry as the handler sees it.
type fakeTerminal struct {
	mu       sync.Mutex
	launch   terminal.Launch
	endpoint terminal.WorkerEndpoint
}

func (f *fakeTerminal) Launch(key, agent, id, cwd, home string) (terminal.Launch, error) {
	return f.launch, nil
}
func (f *fakeTerminal) States() []terminal.Launch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []terminal.Launch{f.launch}
}
func (f *fakeTerminal) BindSession(id string, item sessions.Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launch.Key, f.launch.NativeSessionID = item.Key, item.ID
	return nil
}

func (f *fakeTerminal) BindSessionFromHook(id string, item sessions.Session) error {
	return f.BindSession(id, item)
}
func (f *fakeTerminal) Acknowledge(string) error { return nil }
func (f *fakeTerminal) Supports(string) bool     { return true }
func (f *fakeTerminal) Endpoint(string) (terminal.WorkerEndpoint, error) {
	return f.endpoint, nil
}

type fakeActivity struct{ state sessions.TurnState }

func (f fakeActivity) TurnState(sessions.Session) (sessions.TurnState, error) { return f.state, nil }

// workerStub stands in for the worker's loopback input endpoint.
type workerStub struct {
	mu     sync.Mutex
	bodies []map[string]string
	status int
}

func (w *workerStub) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token-1" || r.URL.Path != "/input" {
			rw.WriteHeader(http.StatusForbidden)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
		w.mu.Lock()
		w.bodies = append(w.bodies, body)
		status := w.status
		w.mu.Unlock()
		if status == 0 {
			status = http.StatusNoContent
		}
		rw.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (w *workerStub) received() []map[string]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]map[string]string(nil), w.bodies...)
}

func inputTestServer(t *testing.T, state sessions.TurnState) (*Server, *workerStub) {
	t.Helper()
	stub := &workerStub{}
	srv := stub.start(t)
	host := strings.TrimPrefix(srv.URL, "http://")
	term := &fakeTerminal{
		launch: terminal.Launch{
			ID: "0123456789abcdef0123456789abcdef", Key: "claude:native-1", Agent: "claude",
			CWD: t.TempDir(), Status: terminal.StatusRunning, Created: time.Now(),
		},
		endpoint: terminal.WorkerEndpoint{Address: host, Token: "token-1"},
	}
	directory := fakeDirectory{items: []sessions.Session{{
		Key: "claude:native-1", ID: "native-1", Agent: "claude", CWD: term.launch.CWD, Updated: time.Now(),
	}}}
	return &Server{
		Sessions: directory, Terminal: term, Activity: fakeActivity{state: state}, AllowedHosts: Hosts("7433"),
	}, stub
}

func TestTerminalInputEncodesBracketedPrompt(t *testing.T) {
	s, stub := inputTestServer(t, sessions.TurnIdle)
	body := `{"id":"req-1","kind":"prompt","text":"第一行\n第二行\u001b[31m"}`
	w := serve(t, s, "POST", "/api/launches/0123456789abcdef0123456789abcdef/input",
		"127.0.0.1:7433", "", "", "application/json", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	received := stub.received()
	if len(received) != 1 {
		t.Fatalf("worker calls = %d", len(received))
	}
	if received[0]["id"] != "req-1" {
		t.Fatalf("idempotency key lost: %+v", received[0])
	}
	want := "\x1b[200~第一行\n第二行[31m\x1b[201~\r"
	if received[0]["text"] != want {
		t.Fatalf("payload = %q, want %q", received[0]["text"], want)
	}
}

func TestTerminalInputRefusesPromptWhileAwaitingApproval(t *testing.T) {
	s, stub := inputTestServer(t, sessions.TurnAwaitingApproval)
	body := `{"id":"req-2","kind":"prompt","text":"继续"}`
	w := serve(t, s, "POST", "/api/launches/0123456789abcdef0123456789abcdef/input",
		"127.0.0.1:7433", "", "", "application/json", body)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "权限确认") {
		t.Fatalf("body = %s", w.Body.String())
	}
	if len(stub.received()) != 0 {
		t.Fatal("a blocked prompt must never reach the worker")
	}
}

func TestTerminalInterruptIsOneByte(t *testing.T) {
	s, stub := inputTestServer(t, sessions.TurnRunningTool)
	body := `{"id":"req-3","kind":"interrupt"}`
	w := serve(t, s, "POST", "/api/launches/0123456789abcdef0123456789abcdef/input",
		"127.0.0.1:7433", "", "", "application/json", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := stub.received()[0]["text"]; got != "\x03" {
		t.Fatalf("interrupt payload = %q", got)
	}
}

func TestTerminalInputValidation(t *testing.T) {
	s, stub := inputTestServer(t, sessions.TurnIdle)
	cases := []struct {
		name string
		path string
		body string
		want int
	}{
		{"missing id", "/api/launches/0123456789abcdef0123456789abcdef/input", `{"kind":"prompt","text":"hi"}`, http.StatusBadRequest},
		{"empty text", "/api/launches/0123456789abcdef0123456789abcdef/input", `{"id":"a","kind":"prompt","text":"  "}`, http.StatusBadRequest},
		{"unknown kind", "/api/launches/0123456789abcdef0123456789abcdef/input", `{"id":"a","kind":"magic"}`, http.StatusBadRequest},
		{"unknown launch", "/api/launches/ffffffffffffffffffffffffffffffff/input", `{"id":"a","kind":"prompt","text":"hi"}`, http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := serve(t, s, "POST", c.path, "127.0.0.1:7433", "", "", "application/json", c.body)
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d (body %s)", w.Code, c.want, w.Body.String())
			}
		})
	}
	if len(stub.received()) != 0 {
		t.Fatalf("invalid requests reached the worker: %+v", stub.received())
	}
}

func TestTerminalInputRefusesStoppedLaunch(t *testing.T) {
	s, _ := inputTestServer(t, sessions.TurnIdle)
	term := s.Terminal.(*fakeTerminal)
	term.launch.Status = terminal.StatusExited
	w := serve(t, s, "POST", "/api/launches/0123456789abcdef0123456789abcdef/input",
		"127.0.0.1:7433", "", "", "application/json", `{"id":"a","kind":"prompt","text":"hi"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d", w.Code)
	}
}

// fakeDirectory serves the bound-session lookup used by /api/status.
type fakeDirectory struct{ items []sessions.Session }

func (d fakeDirectory) List() ([]sessions.Session, string, error) { return d.items, "", nil }
func (d fakeDirectory) Refresh() ([]string, []sessions.WarningDetail, error) {
	return nil, nil, nil
}
func (d fakeDirectory) Get(key string) (sessions.Session, bool, error) {
	for _, item := range d.items {
		if item.Key == key {
			return item, true, nil
		}
	}
	return sessions.Session{}, false, nil
}
func (d fakeDirectory) History(string, int64) (sessions.History, bool, error) {
	return sessions.History{}, false, nil
}
func (d fakeDirectory) Roots() []sessions.Root { return nil }
func (d fakeDirectory) Annotation(string) (sessions.Annotation, error) {
	return sessions.Annotation{}, nil
}
func (d fakeDirectory) SetAnnotation(string, sessions.Annotation) error { return nil }
func (d fakeDirectory) Apply(item sessions.Session) (sessions.Session, error) {
	return item, nil
}

func TestStatusBindsNewLaunchToNativeSession(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	created := time.Now().Add(-time.Minute)
	session := sessions.Session{
		Key: "claude:native-1", ID: "native-1", Agent: "claude", CWD: cwd, Home: home,
		File: "C:/tmp/native-1.jsonl", Updated: time.Now(),
	}
	term := &fakeTerminal{launch: terminal.Launch{
		ID: "0123456789abcdef0123456789abcdef", Key: "new-claude-123", Agent: "claude", CWD: cwd,
		Home: home, DiscoveryReady: true,
		Status: terminal.StatusRunning, Created: created,
	}}
	s := &Server{
		Sessions:     fakeDirectory{items: []sessions.Session{session}},
		Terminal:     term,
		Activity:     fakeActivity{state: sessions.TurnRunningTool},
		AllowedHosts: Hosts("7433"),
	}
	w := serve(t, s, "GET", "/api/status", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var body struct {
		Launches []terminal.Launch `json:"launches"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Launches) != 1 {
		t.Fatalf("launches = %+v", body.Launches)
	}
	launch := body.Launches[0]
	if launch.Key != "claude:native-1" || launch.NativeSessionID != "native-1" {
		t.Fatalf("launch was not bound: %+v", launch)
	}
	if launch.Activity != string(sessions.TurnRunningTool) {
		t.Fatalf("activity = %q", launch.Activity)
	}
	if strings.Contains(w.Body.String(), "native-1.jsonl") {
		t.Fatalf("transcript path leaked: %s", w.Body.String())
	}
}

func TestStatusDoesNotBindUnrelatedDirectory(t *testing.T) {
	term := &fakeTerminal{launch: terminal.Launch{
		ID: "0123456789abcdef0123456789abcdef", Agent: "claude", CWD: t.TempDir(),
		Status: terminal.StatusRunning, Created: time.Now(),
	}}
	s := &Server{
		Sessions: fakeDirectory{items: []sessions.Session{{
			Key: "claude:other", ID: "other", Agent: "claude", CWD: t.TempDir(),
			Updated: time.Now(),
		}}},
		Terminal:     term,
		AllowedHosts: Hosts("7433"),
	}
	w := serve(t, s, "GET", "/api/status", "127.0.0.1:7433", "", "", "", "")
	var body struct {
		Launches []terminal.Launch `json:"launches"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Launches) != 1 || body.Launches[0].Key != "" {
		t.Fatalf("unrelated session was bound: %+v", body.Launches)
	}
}
