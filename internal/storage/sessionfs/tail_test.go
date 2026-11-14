package sessionfs

import (
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/sessions"
)

func TestReadIncrementalTornLineAndReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	body := []byte("{\"type\":\"session_meta\"}")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	first, err := ReadIncrementalLines(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Lines) != 0 || first.NextOffset != 0 {
		t.Fatalf("torn read = %+v", first)
	}
	firstInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !firstInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatal("torn read changed mtime")
	}
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := ReadIncrementalLines(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Lines) != 1 || second.NextOffset == 0 {
		t.Fatalf("complete read = %+v", second)
	}
	// The second write simulates the producer completing its record. The
	// reader itself must leave the file bytes and metadata untouched.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != len(body) || string(after) != string(append(body, '\n')) || beforeInfo.Mode() != afterInfo.Mode() {
		t.Fatal("source read changed unexpectedly")
	}
}

func TestReadIncrementalOversizedLineAdvancesWithoutLoadingBody(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.jsonl")
	line := append([]byte(`{"type":"response_item","payload":{"type":"message","content":"`), make([]byte, 2<<20+128)...)
	line = append(line, []byte(`"}}`)...)
	line = append(line, '\n')
	if err := os.WriteFile(path, line, 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := ReadIncrementalLines(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Lines) != 1 || result.NextOffset != int64(len(line)) {
		t.Fatalf("result = %+v", result)
	}
	if string(result.Lines[0].Data) != `{"oversized":true}` {
		t.Fatalf("placeholder = %q", result.Lines[0].Data)
	}
}

func TestOversizedLineWarningIsGeneratedOnceAcrossDecode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.jsonl")
	line := append([]byte(`{"type":"response_item","payload":{"type":"message","content":"`), make([]byte, 2<<20+128)...)
	line = append(line, []byte(`"}}`)...)
	line = append(line, '\n')
	if err := os.WriteFile(path, line, 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := ReadIncrementalLines(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	var adapter sessions.TranscriptAdapter
	for _, candidate := range agentcatalog.Default().Transcripts() {
		if candidate.Name() == "codex" {
			adapter = candidate
			break
		}
	}
	ok := adapter != nil
	if !ok {
		t.Fatal("codex adapter unavailable")
	}
	_, decodeWarnings := DecodeIncremental(adapter, read.Lines)
	if len(read.Warnings) != 1 || len(decodeWarnings) != 0 {
		t.Fatalf("warnings were duplicated: read=%v decode=%v", read.Warnings, decodeWarnings)
	}
}
