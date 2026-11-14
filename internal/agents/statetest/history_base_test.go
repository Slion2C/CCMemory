package statetest

import (
	"agentrepo/internal/agentcatalog"
	"os"
	"path/filepath"
	"testing"
)

func TestHistoryBaseReadsCodexFirstRecordOnly(t *testing.T) {
	dir := t.TempDir()
	withBase := filepath.Join(dir, "a.jsonl")
	if err := os.WriteFile(withBase, []byte(`{"type":"session_meta","payload":{"history_base":{"thread_id":"t1","end_ordinal_exclusive":3,"end_byte_offset":120}}}`+"\n"+`{"type":"x"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := agentcatalog.Default().HistoryBase(withBase, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if got != `{"thread_id":"t1","end_ordinal_exclusive":3,"end_byte_offset":120}` {
		t.Fatalf("history_base = %s", got)
	}
	noBase := filepath.Join(dir, "b.jsonl")
	if err := os.WriteFile(noBase, []byte(`{"type":"session_meta","payload":{}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := agentcatalog.Default().HistoryBase(noBase, "codex"); err != nil || got != "" {
		t.Fatalf("missing history_base must be empty, got %q %v", got, err)
	}
	if got, err := agentcatalog.Default().HistoryBase(withBase, "claude"); err != nil || got != "" {
		t.Fatalf("claude has no history_base, got %q %v", got, err)
	}
}
