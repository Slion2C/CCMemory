package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/catalog"
	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"github.com/coder/websocket"
)

// countingCatalogDirectory wraps the real Hub directory and counts full
// snapshots, so a hot-path test can prove authorization did not materialize it.
type countingCatalogDirectory struct {
	*catalog.Service
	mu        sync.Mutex
	listCalls int
}

func (d *countingCatalogDirectory) List() ([]sessions.Session, string, error) {
	d.mu.Lock()
	d.listCalls++
	d.mu.Unlock()
	return d.Service.List()
}

func (d *countingCatalogDirectory) listCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.listCalls
}

// concurrentSessionKeyAuthorizer answers the exact-key seam and records every
// key the transport asks about from any goroutine.
type concurrentSessionKeyAuthorizer struct {
	items map[string]sessions.Session
	mu    sync.Mutex
	calls []string
}

func (a *concurrentSessionKeyAuthorizer) AuthorizeSessionKey(_ context.Context, _ []string, key string) (sessions.Session, bool, error) {
	a.mu.Lock()
	a.calls = append(a.calls, key)
	a.mu.Unlock()
	item, ok := a.items[key]
	return item, ok, nil
}

func (a *concurrentSessionKeyAuthorizer) recorded() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls...)
}

// TestRemoteTerminalFrameAuthorizationUsesExactKeyWithoutDirectoryList drives
// the real PTY websocket path. The attach and the periodic viewer heartbeat are
// the per-frame authorization checks; with an injected exact-key authorizer they
// must answer from the session key and never call directory List.
func TestRemoteTerminalFrameAuthorizationUsesExactKeyWithoutDirectoryList(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	directory := &countingCatalogDirectory{Service: srv.Sessions.(*catalog.Service)}
	srv.Sessions = directory
	key := "device:dev_key_remote:claude:key-remote"
	authorizer := &concurrentSessionKeyAuthorizer{items: map[string]sessions.Session{
		key: {Key: key, SyncKey: "claude:key-remote", DeviceID: "dev_key_remote", RepoKey: "git:host/org/key"},
	}}
	srv.SessionKeys = authorizer

	deviceToken := pairBlobDevice(t, srv, "dev_key_remote", []string{"*"})
	control := dialRunner(t, srv, deviceToken)
	defer control.CloseNow()
	accessToken, _, _, err := srv.Auth.IssueToken(context.Background(), "reader", []string{"git:host/org/key"})
	if err != nil {
		t.Fatal(err)
	}
	cookie, principal, err := srv.Auth.LoginToken(context.Background(), accessToken)
	if err != nil {
		t.Fatal(err)
	}
	if principal.Admin {
		t.Fatal("test token must be restricted")
	}

	r := sessions.RunView{ID: "key-run", DeviceID: "dev_key_remote", RuntimeID: "rt-dev_key_remote", NativeKey: "claude:key-remote"}
	e, err := srv.Executions.Apply(context.Background(), "keyrun", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err := srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	dial := func(path string, header http.Header) *websocket.Conn {
		t.Helper()
		c, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+path, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatalf("dial %s: %v (%v)", path, err, res)
		}
		return c
	}
	relay := dial("/api/hub/executions/keyrun/relay", http.Header{"Authorization": []string{"Bearer " + deviceToken}})
	defer relay.CloseNow()
	raw, _ := json.Marshal(claim)
	if err := relay.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	readBrowserFrame(t, relay) // relay readiness

	before := directory.listCount()
	viewer := dial("/api/hub/executions/keyrun/terminal", headerCookie(cookie))
	defer viewer.CloseNow()
	_, mode := readBrowserFrame(t, viewer)
	if wire.ModeAllowsWriting(mode) {
		t.Fatal("terminal writable on attach")
	}
	readBrowserFrame(t, viewer) // current size
	readBrowserFrame(t, viewer) // replay marker
	// Wait for the periodic viewer heartbeat, which re-runs the per-frame
	// authorization check against the committed execution.
	time.Sleep(1500 * time.Millisecond)

	if got := directory.listCount(); got != before {
		t.Fatalf("hot-path authorization called directory List %d times", got-before)
	}
	calls := authorizer.recorded()
	if len(calls) < 2 {
		t.Fatalf("exact-key authorizer calls = %d, want attach + heartbeat", len(calls))
	}
	for _, got := range calls {
		if got != key {
			t.Fatalf("authorizer asked about %q, want %q", got, key)
		}
	}
}
