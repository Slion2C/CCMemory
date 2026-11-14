package hubhttp

import (
	"net"
	"net/http"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	testsupport "agentrepo/internal/testsupport"
	"agentrepo/internal/transport/httpapi"
)

// HubHTTP is a loopback Hub HTTP server over a temporary SQLite/CAS store. It
// exposes just the routes an authenticated Hub serves, without the full app
// composition root, so engine tests can drive real protocol and blob traffic.
type HubHTTP struct {
	*testsupport.Service
	URL      string
	Password string

	server *http.Server
}

// StartHubHTTP opens a temporary Hub store with the given administrator
// password and serves it on a loopback listener. Everything is closed by
// t.Cleanup.
func StartHubHTTP(t *testing.T, password string) *HubHTTP {
	t.Helper()
	svc := testsupport.OpenService(t)
	svc.EnableAuth(password)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		t.Fatalf("listen address: %v", err)
	}
	app := &httpapi.Server{
		Sessions:     svc.Service,
		Blobs:        svc.Blobs(),
		Assets:       nil,
		AllowedHosts: httpapi.Hosts(port),
		Events:       svc.Service,
		Auth:         svc.Authenticator(),
		Devices:      svc.DeviceHub(),
		Executions:   sessions.NewExecutions(svc.DB),
		Protocol:     lineage.New(svc.DB, lineage.Options{}),
		StateEngine:  agentstate.New(claude.State{}, codex.State{}),
	}
	server := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = svc.Close()
	})
	return &HubHTTP{Service: svc, URL: "http://" + listener.Addr().String(), Password: password, server: server}
}
