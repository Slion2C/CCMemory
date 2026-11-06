package app

import (
	"encoding/json"
	"os"
	"testing"
)

func claudeLine(t *testing.T, cwd, role string, content any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type": role, "sessionId": captureSessionID, "cwd": cwd, "version": "2.1.316",
		"message": map[string]any{"role": role, "content": content},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func mustSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}
