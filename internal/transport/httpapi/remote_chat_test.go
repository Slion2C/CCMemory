package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
	"agentrepo/internal/transport/hubclient"
	"github.com/coder/websocket"
)

func TestHubChatUsesBoundRunnerRelayAndFencesInputs(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_chat", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)
	run := sessions.RunView{ID: "chat-run", DeviceID: "dev_chat", RuntimeID: "rt-dev_chat", NativeKey: "native"}
	e, err := srv.Executions.Apply(context.Background(), "chat", sessions.ExecutionRequest{Action: "start", Run: run})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[run.ID].Claim(e.Key)
	_, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	var mu sync.Mutex
	var posts []map[string]string
	ready := make(chan struct{}, 4)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer worker-secret" {
			http.Error(w, "forbidden", 403)
			return
		}
		if r.URL.Path == "/terminal" {
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer ws.CloseNow()
			if _, _, err = ws.Read(r.Context()); err != nil {
				return
			}
			ready <- struct{}{}
			for {
				if _, _, err = ws.Read(r.Context()); err != nil {
					return
				}
			}
		}
		if r.URL.Path != "/input" {
			http.NotFound(w, r)
			return
		}
		var q map[string]string
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		posts = append(posts, q)
		mu.Unlock()
		if q["text"] == "approval" {
			w.WriteHeader(409)
			return
		}
		w.WriteHeader(204)
	}))
	defer worker.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	client := &hubclient.ControlClient{HubURL: server.URL}
	go func() {
		done <- client.Relay(ctx, token, claim, func() (terminal.WorkerEndpoint, error) {
			return terminal.WorkerEndpoint{Address: strings.TrimPrefix(worker.URL, "http://"), Token: "worker-secret"}, nil
		})
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("relay did not stop")
		}
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("worker relay not ready")
	}
	send := func(id, kind, text, runID, holder string) (int, string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"id": id, "kind": kind, "text": text, "runId": runID, "inputHolder": holder})
		req, _ := http.NewRequest(http.MethodPost, server.URL+"/api/hub/executions/chat/chat-input", bytes.NewReader(raw))
		req.Header = headerCookie(admin)
		req.Header.Set("Origin", server.URL)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// Read-only (no input lock holder) must block chat input just like terminal input.
	if code, b := send("readonly", "prompt", "hello", run.ID, ""); code != 409 || !strings.Contains(b, "输入锁") {
		t.Fatalf("readonly chat allowed=%d %s", code, b)
	}
	current, _ := srv.Executions.Get(context.Background(), e.Key)
	owned, err := srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "input", Claim: claim, InputHolder: "browser-holder", InputVersion: current.InputVersion})
	if err != nil {
		t.Fatal(err)
	}
	// Another window without the matching holder token is rejected.
	if code, _ := send("busy", "prompt", "busy", run.ID, "other-browser"); code != 409 {
		t.Fatalf("writer conflict=%d", code)
	}
	for _, kind := range []string{"prompt", "interrupt"} {
		if code, b := send(kind, kind, "hello\nworld\x03", run.ID, "browser-holder"); code != 200 {
			t.Fatalf("%s: %d %s", kind, code, b)
		}
	}
	if code, _ := send("prompt", "prompt", "hello\nworld\x03", run.ID, "browser-holder"); code != 200 {
		t.Fatalf("retry=%d", code)
	}
	mu.Lock()
	if len(posts) != 3 || posts[0]["kind"] != "prompt" || posts[0]["text"] != "hello\nworld" || posts[1]["kind"] != "interrupt" || posts[1]["text"] != "" || posts[0]["id"] != posts[2]["id"] {
		t.Fatalf("worker requests=%+v", posts)
	}
	mu.Unlock()
	if code, b := send("approval", "prompt", "approval", run.ID, "browser-holder"); code != 409 || !strings.Contains(b, "审批") {
		t.Fatalf("approval=%d %s", code, b)
	}
	if code, _ := send("stale", "prompt", "stale", "old-run", "browser-holder"); code != 409 {
		t.Fatalf("stale run=%d", code)
	}
	current, _ = srv.Executions.Get(context.Background(), e.Key)
	if current.InputHolder != "browser-holder" {
		t.Fatalf("chat dropped caller's input lock: %q", current.InputHolder)
	}
	// Releasing the input lock immediately blocks subsequent chat sends.
	_, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "input", Claim: claim, InputVersion: owned.InputVersion})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := send("after-release", "prompt", "blocked", run.ID, "browser-holder"); code != 409 {
		t.Fatalf("released lock allowed chat=%d", code)
	}
	// Re-acquire for the initializing & unknown-run fence checks.
	current, _ = srv.Executions.Get(context.Background(), e.Key)
	_, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "input", Claim: claim, InputHolder: "browser-holder", InputVersion: current.InputVersion})
	if err != nil {
		t.Fatal(err)
	}
	// A fresh Hub session may need its first prompt before a native transcript
	// exists. The terminal input primitive explicitly permits initializing.
	_, err = st.ChangeExecution(context.Background(), e.Key, func(v *sessions.ExecutionView) error {
		r := v.Runs[v.CurrentRun]
		r.State = "initializing"
		v.Runs[r.ID] = r
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, b := send("first", "prompt", "first prompt", run.ID, "browser-holder"); code != 200 {
		t.Fatalf("initializing=%d %s", code, b)
	}
	_, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := send("fenced", "interrupt", "", run.ID, "browser-holder"); code != 409 {
		t.Fatalf("unknown run=%d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 5 {
		t.Fatalf("fenced/busy input reached worker: %d", len(posts))
	}
}
