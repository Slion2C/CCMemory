package httpapi

import (
	"context"
	"net/http"
	"testing"
)

// Host-only terminal management is administrator-only in Hub mode: a restricted
// access token must not spawn a PTY or acknowledge a launch on the Hub host.
// Local mode (no authenticator) stays the machine owner and is covered by the
// existing terminal tests.
func TestHostTerminalManagementRequiresHubAdmin(t *testing.T) {
	srv, _, _, _, _ := newHubServer(t)
	anonymous := hubCall(t, srv, http.MethodPost, "/api/new", "", `{"agent":"codex","cwd":"C:\\work"}`, "", nil)
	if anonymous.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous new session = %d %s", anonymous.Code, anonymous.Body.String())
	}
	issued, err := srv.Auth.IssueAccessToken(context.Background(), "scoped", []string{"git:host/other"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/new", `{"agent":"codex","cwd":"C:\\work"}`},
		{"/api/launches/missing-launch/acknowledge", `{"confirmed":true}`},
	} {
		rec := hubCall(t, srv, http.MethodPost, tc.path, issued.Token, tc.body, "", nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("restricted token %s = %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
}
