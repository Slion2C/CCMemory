package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"agentrepo/internal/agentcatalog"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/storage/sessionfs"
	testsupport "agentrepo/internal/testsupport"
	"agentrepo/internal/testsupport/legacyjson"
)

func streamTestServer(t *testing.T, home string) (*Server, string) {
	t.Helper()
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "claude", Home: home}})
	if _, warnings := catalog.Refresh(); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	assets := fs.FS(fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}})
	srv := httptest.NewServer(nil)
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	s := &Server{
		Sessions:     legacyjson.Legacy{Adapters: agentcatalog.Default().Transcripts(), Catalog: catalog},
		Streams:      sessionfs.Streamer{Adapters: agentcatalog.Default().Transcripts()},
		Assets:       assets,
		AllowedHosts: map[string]bool{host: true, "localhost:" + strings.Split(host, ":")[1]: true},
	}
	srv.Config.Handler = s.Handler()
	return s, srv.URL
}

// readSSEFrame returns the next event name and JSON payload on the stream.
func readSSEFrame(t *testing.T, scanner *bufio.Scanner) (string, []byte) {
	t.Helper()
	event := ""
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			return event, []byte(strings.TrimPrefix(line, "data: "))
		}
	}
	t.Fatalf("stream ended before a data frame (event=%q, err=%v)", event, scanner.Err())
	return "", nil
}

func TestSessionStreamDeliversBacklogAndAppend(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	path := filepath.Join(home, "projects", "D--work-app", claudeTestID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	first := `{"type":"user","sessionId":"` + claudeTestID + `","cwd":` + mustJSONString(t, cwd) +
		`,"message":{"role":"user","content":"开始"}}` + "\n"
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	_, base := streamTestServer(t, home)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	key := sessions.Key("claude", claudeTestID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/sessions/"+key+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("content-type = %q", got)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 1<<20)

	event, data := readSSEFrame(t, scanner)
	if event != "backlog" {
		t.Fatalf("first event = %q", event)
	}
	var frame sessions.StreamFrame
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("backlog payload: %v (%s)", err, data)
	}
	if len(frame.Messages) != 1 || frame.Messages[0].Text != "开始" {
		t.Fatalf("backlog messages = %+v", frame.Messages)
	}
	if frame.NextOffset != int64(len(first)) {
		t.Fatalf("nextOffset = %d", frame.NextOffset)
	}

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	second := `{"type":"assistant","sessionId":"` + claudeTestID + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"go test ./..."}}]}}` + "\n"
	if _, err := file.WriteString(second); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	event, data = readSSEFrame(t, scanner)
	if event != "append" {
		t.Fatalf("second event = %q", event)
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatal(err)
	}
	if len(frame.Messages) != 1 {
		t.Fatalf("append messages = %+v", frame.Messages)
	}
	meta := frame.Messages[0].Meta
	if meta == nil || meta.Kind != sessions.BlockToolCall || meta.CallID != "toolu_1" || meta.Summary != "go test ./..." {
		t.Fatalf("structured metadata missing: %+v", meta)
	}
	if frame.TurnState != sessions.TurnRunningTool {
		t.Fatalf("turnState = %q", frame.TurnState)
	}
}

func TestSessionStreamUnknownSession(t *testing.T) {
	home := t.TempDir()
	_, base := streamTestServer(t, home)
	resp, err := http.Get(base + "/api/sessions/claude:missing/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
