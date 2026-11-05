package livesync

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
)

func decodeAll(head []byte) []sessions.Message {
	if strings.Contains(string(head), "tool-output") {
		return []sessions.Message{{Role: "tool", Text: "TOOL-STDOUT-SECRET"}}
	}
	return []sessions.Message{{Role: "user", Text: string(head)}}
}

func limits() ReadLimits { return ReadLimits{MaxRecords: 100, MaxBytes: 1 << 20, HeadBytes: 64} }

func TestRawRecordsHashRealBytesIncludingLargeAndEmptyLines(t *testing.T) {
	large := strings.Repeat("x", 300) // longer than HeadBytes
	content := "{\"a\":1}\n\n" + large + "\n" + "{\"ü\":\"中文\"}\n"
	path := filepath.Join(t.TempDir(), "r.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := ReadRawRecords(context.Background(), path, 0, limits(), decodeAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 4 {
		t.Fatalf("records = %d, want 4 (including the empty line)", len(recs))
	}
	// Offsets are contiguous and cover the file exactly.
	var expect int64
	for _, r := range recs {
		if r.Offset != expect {
			t.Fatalf("gap at %d: record starts at %d", expect, r.Offset)
		}
		expect = r.EndOffset
	}
	if expect != int64(len(content)) {
		t.Fatalf("records end at %d, file is %d", expect, len(content))
	}
	// The large line hash covers all 301 bytes, not the 64-byte head.
	whole := sha256.Sum256([]byte(large + "\n"))
	if recs[2].RawHash != fmt.Sprintf("%x", whole) {
		t.Fatal("large line must be hashed in full")
	}
	if len(recs[2].Messages) != 0 {
		t.Fatal("a record longer than the decode head must not be decoded")
	}
	if recs[1].RawHash != fmt.Sprintf("%x", sha256.Sum256([]byte("\n"))) {
		t.Fatal("empty line must hash its newline")
	}
}

func TestRawRecordsLeavesIncompleteTailForLater(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.jsonl")
	if err := os.WriteFile(path, []byte("{\"a\":1}\n{\"partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := ReadRawRecords(context.Background(), path, 0, limits(), decodeAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].EndOffset != 8 {
		t.Fatalf("partial line must not be projected: %+v", recs)
	}
}

func TestRawRecordsUnicodeOffsetsUseBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.jsonl")
	content := "{\"t\":\"中文\"}\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := ReadRawRecords(context.Background(), path, 0, limits(), decodeAll)
	if err != nil || len(recs) != 1 || recs[0].EndOffset != int64(len(content)) {
		t.Fatalf("byte offsets must count multi-byte characters: %+v %v", recs, err)
	}
}

func TestProjectionExcludesToolOutputAndArguments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.jsonl")
	if err := os.WriteFile(path, []byte("{\"tool-output\":true}\n{\"user\":\"hi\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := ReadRawRecords(context.Background(), path, 0, limits(), decodeAll)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := PlanProjection(ProjectionState{SourceKey: "s"}, "h", recs[len(recs)-1].EndOffset, recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := batch.Marshal()
	if strings.Contains(string(raw), "TOOL-STDOUT-SECRET") {
		t.Fatal("tool output must never be projected")
	}
	if !strings.Contains(string(raw), "hi") {
		t.Fatal("user text must be projected")
	}
}

func TestReadLimitsStopAndAlwaysProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.jsonl")
	if err := os.WriteFile(path, []byte(strings.Repeat("{\"n\":1}\n", 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := ReadRawRecords(context.Background(), path, 0, ReadLimits{MaxRecords: 3, MaxBytes: 1, HeadBytes: 64}, decodeAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("a tiny byte budget must still advance by one record, got %d", len(recs))
	}
}
