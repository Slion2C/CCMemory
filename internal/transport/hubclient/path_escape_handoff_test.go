package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
)

// Native session keys may contain slashes. They must travel as one escaped path
// segment so a key cannot add a path level or point at another session.
func TestExecutionApprovalURLsEscapeSessionKey(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		if got := r.Header.Get("Authorization"); got != "Bearer ard_test" {
			t.Errorf("authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	client := &ControlClient{HubURL: server.URL}
	ctx := context.Background()
	if _, err := client.CreateApproval(ctx, "ard_test", "native/with slash", sessions.ApprovalRequest{}); err != nil {
		t.Fatalf("create approval: %v", err)
	}
	if _, err := client.ConfirmApproval(ctx, "ard_test", "native/with slash", "answer/with slash", "approve", true, ""); err != nil {
		t.Fatalf("confirm approval: %v", err)
	}
	want := []string{
		"/api/hub/executions/native%2Fwith%20slash/approvals",
		"/api/hub/executions/native%2Fwith%20slash/approvals/answer%2Fwith%20slash/confirm",
	}
	if len(paths) != len(want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("path[%d] = %q, want %q", i, paths[i], want[i])
		}
	}
}

func TestRelayDialURLKeepsEscapedSessionKey(t *testing.T) {
	for _, tc := range []struct {
		hub    string
		scheme string
	}{
		{"http://127.0.0.1:7433", "ws"},
		{"https://hub.example.test", "wss"},
	} {
		got, err := relayDialURL(tc.hub, "claude/native key")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(got, tc.scheme+"://") {
			t.Fatalf("relay URL %q is not %s", got, tc.scheme)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatal(err)
		}
		if u.EscapedPath() != "/api/hub/executions/claude%2Fnative%20key/relay" {
			t.Fatalf("relay path = %q", u.EscapedPath())
		}
		if strings.Contains(got, "%252F") {
			t.Fatalf("relay URL double-escaped the key: %q", got)
		}
	}
}

// A maximum-size summary body is valid, but its JSON wrapper can exceed the
// shared 8 MiB execution-response reader. HandoffSummary must use the larger
// summary bound or a legitimate summary round trip fails.
func TestHandoffSummaryAcceptsMaximumSummaryBody(t *testing.T) {
	body := strings.Repeat("x", int(handoff.MaxSummaryBytes))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hub/handoffs/ho-1/summary" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(handoff.SummaryContent{
			Summary: handoff.Summary{RedactionRuleVersion: "v1"},
			Body:    body,
		})
	}))
	defer server.Close()
	client := &ControlClient{HubURL: server.URL}
	got, err := client.HandoffSummary(context.Background(), "ard_test", "ho-1")
	if err != nil {
		t.Fatalf("maximum summary download: %v", err)
	}
	if len(got.Body) != len(body) {
		t.Fatalf("summary body length = %d, want %d", len(got.Body), len(body))
	}
}

func TestHandoffSummaryMapsTypedStatuses(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusNotFound, handoff.ErrNotFound},
		{http.StatusUnauthorized, runner.ErrUnauthorized},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
		}))
		client := &ControlClient{HubURL: server.URL}
		_, err := client.HandoffSummary(context.Background(), "ard_test", "ho-1")
		server.Close()
		if !errors.Is(err, tc.want) {
			t.Fatalf("status %d error = %v, want %v", tc.status, err, tc.want)
		}
	}
}
