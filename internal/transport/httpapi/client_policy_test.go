package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// policyCall drives the client-policy handler with the navigation headers a real
// browser sends, which the shared helper does not model.
func policyCall(t *testing.T, srv *Server, method, target, session, fetchSite, origin, body string, extra ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Host = "127.0.0.1:7433"
	if session != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
	}
	for _, cookie := range extra {
		req.AddCookie(cookie)
	}
	if fetchSite != "" {
		req.Header.Set("Sec-Fetch-Site", fetchSite)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func remoteOnlyCookieOf(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == remoteOnlyCookie {
			return cookie
		}
	}
	return nil
}

// A phone can switch itself to remote-control-only with one visit and no UI. The
// choice persists in a cookie and is then honoured on every terminal attach.
func TestClientPolicyPersistsRemoteOnlyPerBrowser(t *testing.T) {
	srv, _, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	admin := loginAdmin(t, srv)

	// A cross-site link cannot flip the setting.
	rec := policyCall(t, srv, http.MethodGet, "/api/client-policy?remoteOnly=1", admin, "cross-site", "https://evil.example", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site toggle = %d %s", rec.Code, rec.Body.String())
	}

	// Typing the URL (or following a bookmark) works and sets a persistent cookie.
	rec = policyCall(t, srv, http.MethodGet, "/api/client-policy?remoteOnly=1", admin, "none", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle = %d %s", rec.Code, rec.Body.String())
	}
	found := remoteOnlyCookieOf(t, rec)
	if found == nil || found.Value != "1" || !found.HttpOnly || found.MaxAge <= 0 {
		t.Fatalf("cookie = %+v", found)
	}

	// The persisted choice is what a later terminal attach sees.
	req, _ := http.NewRequest(http.MethodGet, "/api/hub/executions/x/terminal", nil)
	req.AddCookie(found)
	if !remoteOnlyRequested(req) {
		t.Fatal("the persisted choice was not honoured")
	}
	// An explicit query parameter still wins, in both directions.
	off, _ := http.NewRequest(http.MethodGet, "/api/hub/executions/x/terminal?remoteOnly=0", nil)
	off.AddCookie(found)
	if remoteOnlyRequested(off) {
		t.Fatal("an explicit opt-out was ignored")
	}
	on, _ := http.NewRequest(http.MethodGet, "/api/hub/executions/x/terminal?remoteOnly=1", nil)
	if !remoteOnlyRequested(on) {
		t.Fatal("an explicit opt-in was ignored")
	}
	// A fresh browser without the cookie is a normal, fully backing-up client.
	plain, _ := http.NewRequest(http.MethodGet, "/api/hub/executions/x/terminal", nil)
	if remoteOnlyRequested(plain) {
		t.Fatal("a browser without the setting suppressed backups")
	}

	// Turning it off again is possible and takes effect.
	rec = policyCall(t, srv, http.MethodGet, "/api/client-policy?remoteOnly=0", admin, "same-origin", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("disable = %d %s", rec.Code, rec.Body.String())
	}
	if disabled := remoteOnlyCookieOf(t, rec); disabled == nil || disabled.Value != "0" {
		t.Fatalf("disable cookie = %+v", disabled)
	}
}

func TestClientPolicyRejectsUnauthenticatedAndBadInput(t *testing.T) {
	srv, _, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	if rec := policyCall(t, srv, http.MethodGet, "/api/client-policy?remoteOnly=1", "", "none", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous toggle = %d", rec.Code)
	}
	admin := loginAdmin(t, srv)
	if rec := policyCall(t, srv, http.MethodGet, "/api/client-policy", admin, "none", "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing value = %d %s", rec.Code, rec.Body.String())
	}
	// POST keeps the same Origin protection the rest of the API uses.
	if rec := policyCall(t, srv, http.MethodPost, "/api/client-policy", admin, "", "", `{"remoteOnly":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("originless POST = %d %s", rec.Code, rec.Body.String())
	}
	rec := policyCall(t, srv, http.MethodPost, "/api/client-policy", admin, "", "http://127.0.0.1:7433", `{"remoteOnly":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST toggle = %d %s", rec.Code, rec.Body.String())
	}
	if cookie := remoteOnlyCookieOf(t, rec); cookie == nil || cookie.Value != "1" {
		t.Fatalf("POST cookie = %+v", cookie)
	}
}
