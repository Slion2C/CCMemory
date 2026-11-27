package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"agentrepo/internal/auth"
)

type fakeTailscaleProxy struct {
	status    TailscaleProxyStatus
	statusErr error
	applyOut  TailscaleProxyResult
	applyErr  error
	rollOut   TailscaleProxyResult
	rollErr   error
	applied   [2]string
	rolled    [2]string
}

func (f *fakeTailscaleProxy) Status() (TailscaleProxyStatus, error) {
	if f.statusErr != nil {
		return TailscaleProxyStatus{}, f.statusErr
	}
	return f.status, nil
}

func (f *fakeTailscaleProxy) Apply(client, revision string) (TailscaleProxyResult, error) {
	f.applied = [2]string{client, revision}
	return f.applyOut, f.applyErr
}

func (f *fakeTailscaleProxy) Rollback(client, operationID string) (TailscaleProxyResult, error) {
	f.rolled = [2]string{client, operationID}
	return f.rollOut, f.rollErr
}

func localProxyServer(capability TailscaleProxy) *Server {
	return &Server{AllowedHosts: Hosts("7433"), TailscaleProxy: capability}
}

func TestTailscaleProxyStatusListsClients(t *testing.T) {
	capability := &fakeTailscaleProxy{status: TailscaleProxyStatus{
		SystemProxy: TailscaleProxySystemProxy{Enabled: true, Server: "127.0.0.1:7890", Bypass: []string{"localhost", "*.ts.net"}, OwningClient: "flclash"},
		Clients: []TailscaleProxyClient{{
			Client: "flclash", Name: "FlClash", Version: "0.9.3", Running: true,
			Mode: "system-proxy", Status: "ready", Present: []string{"*.ts.net"}, Revision: "6964:abc",
		}},
	}}
	w := serve(t, localProxyServer(capability), "GET", "/api/local/tailscale-proxy", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	var payload TailscaleProxyStatus
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Clients) != 1 || payload.Clients[0].Client != "flclash" || payload.Clients[0].Revision == "" {
		t.Fatalf("payload = %+v", payload)
	}
	body := w.Body.String()
	for _, forbidden := range []string{"token", "password", "subscription", "proxy-groups"} {
		if strings.Contains(strings.ToLower(body), forbidden) {
			t.Fatalf("status leaked %q: %s", forbidden, body)
		}
	}
}

func TestTailscaleProxyStatusEmptyClientsIsArray(t *testing.T) {
	w := serve(t, localProxyServer(&fakeTailscaleProxy{}), "GET", "/api/local/tailscale-proxy", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"clients":[]`) {
		t.Fatalf("clients must serialize as []: %s", w.Body.String())
	}
}

func TestTailscaleProxyApplyPassesRevision(t *testing.T) {
	capability := &fakeTailscaleProxy{applyOut: TailscaleProxyResult{State: "applied", OperationID: "op-1", Message: "已追加 *.ts.net"}}
	body := `{"client":"flclash","revision":"6964:abc"}`
	w := serve(t, localProxyServer(capability), "POST", "/api/local/tailscale-proxy/apply", "127.0.0.1:7433", "", "", "application/json", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if capability.applied != [2]string{"flclash", "6964:abc"} {
		t.Fatalf("apply args = %v", capability.applied)
	}
	var result TailscaleProxyResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if result.State != "applied" || result.OperationID != "op-1" {
		t.Fatalf("result = %+v", result)
	}
}

func TestTailscaleProxyApplyMapsStaleRevisionToConflict(t *testing.T) {
	capability := &fakeTailscaleProxy{applyErr: ErrStaleProxyRevision}
	body := `{"client":"flclash","revision":"stale"}`
	w := serve(t, localProxyServer(capability), "POST", "/api/local/tailscale-proxy/apply", "127.0.0.1:7433", "", "", "application/json", body)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
}

func TestTailscaleProxyApplyRejectsUnknownClientAndFields(t *testing.T) {
	capability := &fakeTailscaleProxy{}
	cases := []struct {
		name   string
		body   string
		expect int
	}{
		{"unknown client", `{"client":"v2ray","revision":""}`, http.StatusBadRequest},
		{"unknown field", `{"client":"flclash","revision":"","extra":1}`, http.StatusBadRequest},
		{"not json", `client=flclash`, http.StatusBadRequest},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			w := serve(t, localProxyServer(capability), "POST", "/api/local/tailscale-proxy/apply", "127.0.0.1:7433", "", "", "application/json", test.body)
			if w.Code != test.expect {
				t.Fatalf("status = %d, want %d (%s)", w.Code, test.expect, w.Body.String())
			}
		})
	}
	if capability.applied != [2]string{} {
		t.Fatalf("capability was called for a rejected request: %v", capability.applied)
	}
}

func TestTailscaleProxyRollbackRequiresOperationID(t *testing.T) {
	capability := &fakeTailscaleProxy{rollOut: TailscaleProxyResult{State: "restored"}}
	w := serve(t, localProxyServer(capability), "POST", "/api/local/tailscale-proxy/rollback", "127.0.0.1:7433", "", "", "application/json", `{"client":"flclash","operationId":""}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	w = serve(t, localProxyServer(capability), "POST", "/api/local/tailscale-proxy/rollback", "127.0.0.1:7433", "", "", "application/json", `{"client":"flclash","operationId":"op-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if capability.rolled != [2]string{"flclash", "op-1"} {
		t.Fatalf("rollback args = %v", capability.rolled)
	}
}

// hubAuthStub only needs to be non-nil: Local-mode availability is decided by
// Auth being nil, so Hub mode must refuse the routes before they run.
type hubAuthStub struct{ AuthService }

func (hubAuthStub) Authenticate(context.Context, string) (auth.AuthPrincipal, error) {
	// An anonymous caller: the real authenticator reports "not logged in" rather
	// than a storage error, which is what Hub mode must answer here.
	return auth.AuthPrincipal{}, nil
}

func TestTailscaleProxyRoutesOnlyExistInLocalMode(t *testing.T) {
	capability := &fakeTailscaleProxy{}
	s := &Server{AllowedHosts: Hosts("7434"), TailscaleProxy: capability, Auth: &hubAuthStub{}}
	for _, request := range []struct {
		method string
		path   string
		body   string
	}{
		{"GET", "/api/local/tailscale-proxy", ""},
		{"POST", "/api/local/tailscale-proxy/apply", `{"client":"flclash","revision":""}`},
		{"POST", "/api/local/tailscale-proxy/rollback", `{"client":"flclash","operationId":"op"}`},
	} {
		w := serve(t, s, request.method, request.path, "127.0.0.1:7434", "", "", "application/json", request.body)
		// Either the auth layer or the handler refuses it; what matters is that a
		// Hub process cannot reach the capability.
		if w.Code == http.StatusOK {
			t.Fatalf("%s %s succeeded in hub mode: %s", request.method, request.path, w.Body.String())
		}
		switch w.Code {
		case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
		default:
			t.Fatalf("%s %s status = %d, want a refusal", request.method, request.path, w.Code)
		}
	}
	if capability.applied != [2]string{} || capability.rolled != [2]string{} {
		t.Fatal("hub mode reached the capability")
	}
}

func TestTailscaleProxyStatusFailureIsReported(t *testing.T) {
	capability := &fakeTailscaleProxy{statusErr: errors.New("registry unavailable")}
	w := serve(t, localProxyServer(capability), "GET", "/api/local/tailscale-proxy", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
}
