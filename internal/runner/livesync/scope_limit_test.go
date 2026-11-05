package livesync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A single complete record larger than the scope cap must not look like "nothing
// new". ReadScope reports it, so the caller stops instead of returning success forever.
func TestReadScopeBlocksOversizedRecordExplicitly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	// 64 bytes with no newline, against a 16 byte cap, is one record over the cap.
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, next, err := ReadScope(context.Background(), path, 0, 16)
	if !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized record must be reported, got raw=%d next=%d err=%v", len(raw), next, err)
	}
}

// A shorter trailing record without a newline is still being written. It waits and
// is not an error.
func TestReadScopeWaitsForIncompleteTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, next, err := ReadScope(context.Background(), path, 0, 16)
	if err != nil || raw != nil || next != 0 {
		t.Fatalf("an incomplete tail must wait: raw=%d next=%d err=%v", len(raw), next, err)
	}
}

// A complete record that fits the cap is returned up to its newline.
func TestReadScopeReturnsCompleteRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	if err := os.WriteFile(path, []byte("{\"a\":1}\n{\"b\":2}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, next, err := ReadScope(context.Background(), path, 0, 1024)
	if err != nil || string(raw) != "{\"a\":1}\n{\"b\":2}\n" || next != int64(len(raw)) {
		t.Fatalf("raw=%q next=%d err=%v", raw, next, err)
	}
}
