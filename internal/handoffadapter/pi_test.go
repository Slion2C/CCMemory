package handoffadapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents/pi"
)

func writePiSession(t *testing.T, home, cwd, id string) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", pi.EncodeSessionDir(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "2026-01-02T03-04-05-006Z_"+id+".jsonl")
	lines := []any{
		map[string]any{"type": "session", "version": 3, "id": id, "timestamp": "2026-01-02T03:04:05.006Z", "cwd": cwd},
		map[string]any{"type": "message", "id": "a1", "parentId": nil, "timestamp": "2026-01-02T03:04:05.006Z", "message": map[string]any{"role": "user", "content": "first prompt", "timestamp": 1}},
		map[string]any{"type": "message", "id": "a2", "parentId": "a1", "timestamp": "2026-01-02T03:04:06.006Z", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "answer"}}, "stopReason": "stop", "timestamp": 2}},
		map[string]any{"type": "message", "id": "a3", "parentId": "a2", "timestamp": "2026-01-02T03:04:07.006Z", "message": map[string]any{"role": "user", "content": "second prompt", "timestamp": 3}},
	}
	var body []byte
	for _, line := range lines {
		raw, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		body = append(body, raw...)
		body = append(body, '\n')
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPiSourceUserMessages(t *testing.T) {
	home := t.TempDir()
	cwd := filepath.Join(t.TempDir(), "project")
	id := "0194b4d2-8c7a-7b30-9f11-123456789abc"
	writePiSession(t, home, cwd, id)

	msgs, err := (&piSourceNative{}).UserMessages(home, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0] != "first prompt" || msgs[1] != "second prompt" {
		t.Fatalf("UserMessages = %+v", msgs)
	}
}

func TestPiTargetReadSession(t *testing.T) {
	home := t.TempDir()
	cwd := filepath.Join(t.TempDir(), "project")
	id := "0194b4d2-8c7a-7b30-9f11-123456789abc"
	path := writePiSession(t, home, cwd, id)

	creation, err := (&piTargetNative{}).ReadSession(context.Background(), ReadRequest{
		ThreadID: id,
		Home:     home,
		CWD:      cwd,
	})
	if err != nil {
		t.Fatal(err)
	}
	if creation.TargetIdentity.ThreadID != id || creation.TargetIdentity.NativePath != path {
		t.Fatalf("identity = %+v", creation.TargetIdentity)
	}
	if creation.TargetIdentity.NativeKey == "" || creation.TargetIdentity.FileInstanceID == "" {
		t.Fatalf("identity missing keys: %+v", creation.TargetIdentity)
	}
	if len(creation.Lines) != 4 || !creation.Head.Valid() {
		t.Fatalf("transcript = %d lines, head %+v", len(creation.Lines), creation.Head)
	}
}
