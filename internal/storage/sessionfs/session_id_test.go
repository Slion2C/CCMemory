package sessionfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	sessions "agentrepo/internal/sessions"
)

type fakeCustomIDTranscript struct {
	name  string
	allow func(string) bool
}

func (f fakeCustomIDTranscript) Name() string                    { return f.name }
func (f fakeCustomIDTranscript) RootDir(home string) string      { return filepath.Join(home, "sessions") }
func (f fakeCustomIDTranscript) Match(rel string) bool           { return strings.HasSuffix(rel, ".jsonl") }
func (f fakeCustomIDTranscript) Titles(string) map[string]string { return nil }
func (f fakeCustomIDTranscript) ResumeArgs(id string) []string   { return []string{"-s", id} }
func (f fakeCustomIDTranscript) Decode([]byte) ([]sessions.Message, []sessions.Warning) {
	return nil, nil
}
func (f fakeCustomIDTranscript) Inspect(path string, size int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return sessions.TranscriptInfo{}, nil, err
	}
	id := strings.TrimSpace(string(raw))
	return sessions.TranscriptInfo{
		ID:    id,
		CWD:   filepath.Dir(path),
		Title: id,
	}, nil, nil
}
func (f fakeCustomIDTranscript) ValidSessionID(id string) bool { return f.allow(id) }

func TestCatalogScanSessionIDValidation(t *testing.T) {
	customHome := t.TempDir()
	customDir := filepath.Join(customHome, "sessions")
	if err := os.MkdirAll(customDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "ok.jsonl"), []byte("ses_scan_001\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	permissiveHome := t.TempDir()
	permissiveDir := filepath.Join(permissiveHome, "sessions")
	if err := os.MkdirAll(permissiveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(permissiveDir, "bad.jsonl"), []byte("../escape\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cat := New(
		[]sessions.Root{
			{Agent: "custom", Home: customHome},
			{Agent: "permissive", Home: permissiveHome},
		},
		fakeCustomIDTranscript{name: "custom", allow: func(id string) bool { return strings.HasPrefix(id, "ses_") }},
		fakeCustomIDTranscript{name: "permissive", allow: func(string) bool { return true }},
	)
	items, warnings := cat.Refresh()

	if len(items) != 1 || items[0].Agent != "custom" || items[0].ID != "ses_scan_001" {
		t.Fatalf("expected only custom ses_ session listed, got %+v (warnings=%v)", items, warnings)
	}
	if len(warnings) == 0 {
		t.Fatal("expected warning when permissive adapter yielded path-like ID")
	}
}
