package httpapi

import (
	"agentrepo/internal/sessions"
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExecutionCommitPublishesTransientSSEInvalidation(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	cookie := loginAdmin(t, srv)
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/events", nil)
	req.Header = headerCookie(cookie)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("SSE status %d", response.StatusCode)
	}
	reader := bufio.NewReader(response.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != ": connected\n" {
		t.Fatalf("SSE not immediately connected: %q %v", line, err)
	}
	_, _ = reader.ReadString('\n')
	result := hubCall(t, srv, "POST", "/api/hub/executions/push-test", "", `{"action":"start","run":{"id":"push-run","deviceId":"local-device","runtimeId":"local-runtime","nativeKey":"local-native"}}`, "http://127.0.0.1:7433", headerCookie(cookie))
	if result.Code != 200 {
		t.Fatalf("start %d %s", result.Code, result.Body.String())
	}
	var frame strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		frame.WriteString(line)
		if line == "\n" {
			break
		}
	}
	raw := frame.String()
	if !strings.Contains(raw, "event: change\n") || !strings.Contains(raw, `"resource":"executions"`) {
		t.Fatalf("missing invalidation: %s", raw)
	}
	if strings.Contains(raw, "id:") || strings.Contains(raw, "push-run") || strings.Contains(raw, "local-native") {
		t.Fatalf("invalidation leaked identity or modified replay cursor: %s", raw)
	}
}

func TestLocalRefreshOnlyInvalidatesChangedDirectory(t *testing.T) {
	srv, _, _, key, _ := newHubServer(t)
	if _, _, err := srv.Sessions.Refresh(); err != nil {
		t.Fatal(err)
	}
	stream, unsubscribe := srv.Sessions.(EventService).SubscribeEvents()
	defer unsubscribe()
	if _, _, err := srv.Sessions.Refresh(); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-stream:
		t.Fatalf("unchanged scan published: %+v", event)
	default:
	}
	item, ok, err := srv.Sessions.Get(key)
	if err != nil || !ok {
		t.Fatal("missing fixture")
	}
	changed := time.Now().Add(time.Second)
	if err = os.Chtimes(item.File, changed, changed); err != nil {
		t.Fatal(err)
	}
	if _, _, err = srv.Sessions.Refresh(); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-stream:
		if event.EventType != "directory_changed" || event.Seq != 0 {
			t.Fatalf("bad directory event: %+v", event)
		}
	default:
		t.Fatal("changed native directory did not invalidate clients")
	}
}
