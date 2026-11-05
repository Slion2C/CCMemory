package livesync

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
)

const srcKey = "codex:019dfd10-0000-7000-8000-000000000001"

// makeRecords builds contiguous complete records of the given raw lines,
// starting at offset start.
func makeRecords(start int64, lines ...string) []SourceRecord {
	out := make([]SourceRecord, 0, len(lines))
	off := start
	for _, line := range lines {
		raw := []byte(line + "\n")
		out = append(out, SourceRecord{
			Offset: off, EndOffset: off + int64(len(raw)), Raw: raw,
			Messages: []sessions.SyncedMessage{{Role: "user", Kind: "text", Text: line}},
		})
		off += int64(len(raw))
	}
	return out
}

func sizeOf(recs []SourceRecord) int64 {
	if len(recs) == 0 {
		return 0
	}
	return recs[len(recs)-1].EndOffset
}

func TestProjectionFixedMarkersNeverClaimCanonicalOrRecoverable(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`, `{"b":2}`)
	b, err := PlanProjection(ProjectionState{SourceKey: srcKey}, "head-1", sizeOf(recs), recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b.Schema != ProjectionSchema || b.Mode != ProjectionMode || b.Canonical || b.Recoverable {
		t.Fatalf("projection must be history-only and non-canonical: %+v", b)
	}
	if !b.Rebase || b.Generation != 1 {
		t.Fatalf("first projection must start generation 1 with rebase: %+v", b)
	}
	if len(b.Records) != 2 || b.End.Records != 2 || b.End.Offset != sizeOf(recs) {
		t.Fatalf("unexpected envelope: %+v", b)
	}
}

func TestProjectionAckAdvancesOnceAndReplayIsNoop(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`, `{"b":2}`)
	state := ProjectionState{SourceKey: srcKey}
	b, err := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	next, err := ApplyAck(state, b)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ApplyAck(next, b)
	if err != nil || again != next {
		t.Fatalf("replayed ACK must be a no-op, got %+v err %v", again, err)
	}
	// Planning the same source again must find nothing new.
	empty, err := PlanProjection(next, "h", sizeOf(recs), recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !empty.Empty() {
		t.Fatalf("already-projected records were resent: %+v", empty)
	}
}

func TestProjectionSkipsRecordsThatStateAlreadyCovers(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`, `{"b":2}`, `{"c":3}`)
	state := ProjectionState{SourceKey: srcKey, Generation: 1, FileHeadHash: "h",
		ProjectionHead: ProjectionHead{Offset: recs[0].EndOffset, Records: 1, Head: chain("", sha256Hex(recs[0].Raw))}}
	b, err := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Records) != 2 || b.Records[0].Offset != recs[1].Offset {
		t.Fatalf("duplicate records were not skipped: %+v", b.Records)
	}
	if b.Start != state.ProjectionHead {
		t.Fatalf("batch must start at the local position")
	}
}

func TestProjectionGapIsRejected(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`, `{"b":2}`)
	recs[1].Offset += 3 // hole between the two records
	recs[1].EndOffset += 3
	_, err := PlanProjection(ProjectionState{SourceKey: srcKey}, "h", 100, recs, nil)
	if !errors.Is(err, ErrProjectionGap) {
		t.Fatalf("want ErrProjectionGap, got %v", err)
	}
}

func TestProjectionRewriteStartsNewGenerationFromZero(t *testing.T) {
	old := makeRecords(0, `{"a":1}`, `{"b":2}`)
	state := ProjectionState{SourceKey: srcKey}
	b, _ := PlanProjection(state, "old-head", sizeOf(old), old, nil)
	state, _ = ApplyAck(state, b)

	// Same length, different first record: the file was replaced.
	rewritten := makeRecords(0, `{"x":9}`, `{"b":2}`)
	_, err := PlanProjection(state, "new-head", sizeOf(rewritten), rewritten[1:], nil)
	if !errors.Is(err, ErrNeedFullRead) {
		t.Fatalf("rewrite with a partial read must ask for a full read, got %v", err)
	}
	full, err := PlanProjection(state, "new-head", sizeOf(rewritten), rewritten, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !full.Rebase || full.Generation != state.Generation+1 || full.Start.Records != 0 || len(full.Records) != 2 {
		t.Fatalf("rewrite must restart the projection: %+v", full)
	}
	next, err := ApplyAck(state, full)
	if err != nil {
		t.Fatal(err)
	}
	if next.Generation != 2 || next.FileHeadHash != "new-head" || next.Records != 2 {
		t.Fatalf("unexpected state after rebase: %+v", next)
	}
}

func TestProjectionTruncationTriggersRebase(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`, `{"b":2}`, `{"c":3}`)
	state := ProjectionState{SourceKey: srcKey}
	b, _ := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	state, _ = ApplyAck(state, b)

	short := makeRecords(0, `{"a":1}`)
	full, err := PlanProjection(state, "h", sizeOf(short), short, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !full.Rebase || full.Generation != 2 {
		t.Fatalf("truncation must rebase: %+v", full)
	}
}

func TestProjectionStaleAckIsRejected(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`, `{"b":2}`)
	state := ProjectionState{SourceKey: srcKey}
	b, _ := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	other := ProjectionState{SourceKey: srcKey, Generation: 1, FileHeadHash: "h",
		ProjectionHead: ProjectionHead{Offset: 5, Records: 1, Head: "other"}}
	if _, err := ApplyAck(other, b); !errors.Is(err, ErrProjectionAckMismatch) {
		t.Fatalf("stale ACK must not move the cursor, got %v", err)
	}
}

func TestProjectionRedactsTextButHashesRawBytes(t *testing.T) {
	recs := makeRecords(0, `{"secret":"sk-123"}`)
	redact := func(s string) string { return strings.ReplaceAll(s, "sk-123", "[REDACTED]") }
	b, err := PlanProjection(ProjectionState{SourceKey: srcKey}, "h", sizeOf(recs), recs, redact)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := b.Marshal()
	if strings.Contains(string(raw), "sk-123") {
		t.Fatal("envelope leaked a secret")
	}
	if b.Records[0].RawHash != sha256Hex(recs[0].Raw) {
		t.Fatal("raw hash must cover the unredacted record bytes")
	}
	if recs[0].Messages[0].Text != `{"secret":"sk-123"}` {
		t.Fatal("redaction must not mutate the caller's messages")
	}
}

func TestProjectionBatchIDIsDeterministicAndContentBound(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`)
	a, _ := PlanProjection(ProjectionState{SourceKey: srcKey}, "h", sizeOf(recs), recs, nil)
	b, _ := PlanProjection(ProjectionState{SourceKey: srcKey}, "h", sizeOf(recs), recs, nil)
	if a.BatchID != b.BatchID {
		t.Fatal("same input must give the same batch ID")
	}
	other := makeRecords(0, `{"a":2}`)
	c, _ := PlanProjection(ProjectionState{SourceKey: srcKey}, "h", sizeOf(other), other, nil)
	if c.BatchID == a.BatchID {
		t.Fatal("different records must give a different batch ID")
	}
	x1, _ := a.Marshal()
	x2, _ := b.Marshal()
	if string(x1) != string(x2) {
		t.Fatal("equal batches must marshal to equal bytes")
	}
}

func TestProjectionEnvelopeIsBoundedPerBatch(t *testing.T) {
	lines := make([]string, MaxProjectionRecords+10)
	for i := range lines {
		lines[i] = fmt.Sprintf(`{"n":%d}`, i)
	}
	recs := makeRecords(0, lines...)
	state := ProjectionState{SourceKey: srcKey}
	first, err := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Records) != MaxProjectionRecords {
		t.Fatalf("first envelope has %d records", len(first.Records))
	}
	state, _ = ApplyAck(state, first)
	second, err := PlanProjection(state, "h", sizeOf(recs), recs[MaxProjectionRecords:], nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Records) != 10 || second.End.Records != int64(len(recs)) {
		t.Fatalf("second envelope must continue the chain: %+v", second.End)
	}
}
