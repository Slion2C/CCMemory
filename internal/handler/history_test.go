package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/local"
)

// writeCodexTranscriptLines writes an arbitrary synthetic Codex transcript.
func writeCodexTranscriptLines(t *testing.T, home, cwd string, lines ...any) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "10", "28", "rollout-history.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, line := range lines {
		data, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeLongCodexTranscript writes a session large enough to span several
// history pages and returns its path plus the chronological message texts.
func writeLongCodexTranscript(t *testing.T, home, cwd string, records int) (string, []string) {
	t.Helper()
	lines := []any{
		map[string]any{
			"timestamp": "2026-10-28T09:00:00Z",
			"type":      "session_meta",
			"payload":   map[string]any{"id": testID, "cwd": cwd},
		},
	}
	texts := make([]string, 0, records)
	for i := 0; i < records; i++ {
		text := fmt.Sprintf("历史记录 %03d", i)
		texts = append(texts, text)
		lines = append(lines, map[string]any{
			"timestamp": "2026-10-28T09:00:01Z",
			"type":      "response_item",
			"payload": map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]string{"type": "input_text", "text": text + " " + strings.Repeat("x", 12000)},
				},
			},
		})
	}
	path := writeCodexTranscriptLines(t, home, cwd, lines...)
	return path, texts
}

func TestHistoryEndpointPaginatesWithoutOverlap(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	path, wantMessages := writeLongCodexTranscript(t, codexHome, cwd, 250)
	beforeHash := hashFile(t, path)
	s := testServer(t, codexHome)

	key := local.Key("codex", testID)
	base := "/api/sessions/" + key + "/history"

	w := serve(t, s, "GET", base, "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("latest page: %d %s", w.Code, w.Body.String())
	}
	var latest model.History
	if err := json.Unmarshal(w.Body.Bytes(), &latest); err != nil {
		t.Fatal(err)
	}
	if latest.Messages == nil || latest.Warnings == nil {
		t.Fatalf("messages and warnings must encode as arrays: %s", w.Body.String())
	}
	if !latest.HasMore || latest.Before <= 0 {
		t.Fatalf("expected an older page: hasMore=%v before=%d", latest.HasMore, latest.Before)
	}

	var collected []string
	page := latest
	before := int64(0)
	for pages := 0; ; pages++ {
		pageTexts := make([]string, 0, len(page.Messages))
		for _, message := range page.Messages {
			if message.Role != "user" && message.Role != "assistant" && message.Role != "tool" {
				t.Fatalf("unexpected role %q", message.Role)
			}
			pageTexts = append(pageTexts, message.Text)
		}
		collected = append(pageTexts, collected...)
		if !page.HasMore {
			break
		}
		if pages > 20 {
			t.Fatal("pagination made no progress")
		}
		before = page.Before
		w = serve(t, s, "GET", fmt.Sprintf("%s?before=%d", base, before), "127.0.0.1:7433", "", "", "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("older page: %d %s", w.Code, w.Body.String())
		}
		page = model.History{}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Before >= before {
			t.Fatalf("cursor did not move backwards: %d -> %d", before, page.Before)
		}
	}

	if len(collected) != len(wantMessages) {
		t.Fatalf("want %d messages across pages, got %d", len(wantMessages), len(collected))
	}
	seen := map[string]bool{}
	for i, text := range collected {
		if seen[text] {
			t.Fatalf("message %d appeared twice across pages", i)
		}
		seen[text] = true
		if !strings.HasPrefix(text, wantMessages[i]) {
			t.Fatalf("message %d out of order: %q", i, text[:min(len(text), 40)])
		}
	}

	if after := hashFile(t, path); after != beforeHash {
		t.Fatal("reading history through the API changed native transcript bytes")
	}
}

func TestHistoryEndpointValidation(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	writeLongCodexTranscript(t, codexHome, cwd, 250)
	s := testServer(t, codexHome)
	key := local.Key("codex", testID)
	base := "/api/sessions/" + key + "/history"

	cases := []struct {
		name string
		path string
		want int
	}{
		{name: "invalid cursor", path: base + "?before=abc", want: http.StatusBadRequest},
		{name: "negative cursor", path: base + "?before=-1", want: http.StatusBadRequest},
		{name: "stale cursor", path: base + "?before=999999999", want: http.StatusConflict},
		{name: "unknown session", path: "/api/sessions/deadbeef/history", want: http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := serve(t, s, "GET", c.path, "127.0.0.1:7433", "", "", "", "")
			if w.Code != c.want {
				t.Fatalf("status = %d want %d body=%s", w.Code, c.want, w.Body.String())
			}
			var failure map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || failure["error"] == "" {
				t.Fatalf("error response is not the shared JSON shape: %q", w.Body.String())
			}
		})
	}
}
