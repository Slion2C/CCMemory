package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"agentrepo/internal/handoff"
)

// A deleted handoff answers 404. The source Runner must receive the typed
// not-found sentinel so its cut cleanup treats the record as terminal instead
// of logging a transient failure on every poll.
func TestHandoffStatusMaps404ToNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hub/handoffs/ho-1/status" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"交接记录不存在"}`))
	}))
	defer server.Close()
	client := &ControlClient{HubURL: server.URL}
	_, err := client.Handoff(context.Background(), "ard_test", "ho-1")
	if !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("err = %v, want handoff.ErrNotFound", err)
	}
}
