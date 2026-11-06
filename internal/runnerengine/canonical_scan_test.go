package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// On a long history, a change parses only the records after the cached cut. The result
// covers the new records, and it does not grow with the length of the history.
func TestIncrementalCanonicalScanParsesOnlyNewRecords(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3000)
	live := f.liveFor(t)

	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Lines) != 3000 {
		t.Fatalf("full read parsed %d records, want 3000", len(full.Lines))
	}
	head := full.Heads[len(full.Heads)-1]

	const added = 5
	for i := 0; i < added; i++ {
		appendRecord(t, f, fmt.Sprintf("new record %d", i))
	}
	reads := live.transcriptReads.Load()
	inc, err := live.readCanonicalScan(ctx, f.item, head)
	if err != nil {
		t.Fatal(err)
	}
	if inc.Base.Records != head.Records {
		t.Fatalf("incremental transcript base %d, want the cached head %d", inc.Base.Records, head.Records)
	}
	if len(inc.Lines) != added || len(inc.Heads) != added+1 {
		t.Fatalf("parsed %d lines and %d heads for %d new records: the history was reparsed", len(inc.Lines), len(inc.Heads), added)
	}
	if live.transcriptReads.Load() != reads+1 {
		t.Fatalf("a change must perform exactly one parse, got %d", live.transcriptReads.Load()-reads)
	}
}

// The flush sends only the new tail through the incremental transcript, and the liveHub's head
// advances to the local end. The batch covers the appended records and nothing before them.
func TestIncrementalFlushSendsOnlyTheNewTail(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	if got := f.hub.state.HistoryHead.Records; got != 3 {
		t.Fatalf("initial flush head = %d, want 3", got)
	}
	batches := len(f.hub.batchIDs)

	appendRecord(t, f, "first new")
	appendRecord(t, f, "second new")
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("incremental flush: %v", err)
	}
	if got := f.hub.state.HistoryHead.Records; got != 5 {
		t.Fatalf("incremental flush head = %d, want 5", got)
	}
	if n := len(f.hub.batchIDs) - batches; n != 1 {
		t.Fatalf("the two new records must go in one batch, got %d", n)
	}
}

// An unchanged file, with the liveHub at the cached head, is not read at all.
func TestUnchangedCanonicalScanReadsNothing(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 40)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := full.Heads[len(full.Heads)-1]
	reads := live.transcriptReads.Load()
	if _, err := live.readCanonicalScan(ctx, f.item, head); err != nil {
		t.Fatal(err)
	}
	if live.transcriptReads.Load() != reads {
		t.Fatal("an unchanged native file must not be read again")
	}
}

// A rewritten prefix no longer matches the cached digest. The whole file is read again
// from the start, and the transcript has no base.
func TestRewrittenPrefixFallsBackToFullRead(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 20)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := full.Heads[len(full.Heads)-1]

	var lines []string
	for i := 0; i < 25; i++ {
		lines = append(lines, claudeLine(t, f.item.Home, "user", strings.Repeat("rewritten ", i+1)))
	}
	if err := os.WriteFile(f.file, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err := live.readCanonicalScan(ctx, f.item, head)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Base != (lineage.Head{}) || len(scan.Lines) != 25 {
		t.Fatalf("a rewritten prefix must be read from the start: base=%+v lines=%d", scan.Base, len(scan.Lines))
	}
}

// Concern 1. A head with the same record count but a different chain hash is not the
// cached head. It must not take the empty-tail shortcut, so the caller sees the full
// transcript and the divergence is reported by FlushCanonical.
func TestDivergentSameCountHeadDoesNotTakeCachedShortcut(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 30)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := full.Heads[len(full.Heads)-1]
	divergent := head
	divergent.Hash = strings.Repeat("0", len(head.Hash))
	scan, err := live.readCanonicalScan(ctx, f.item, divergent)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Base != (lineage.Head{}) {
		t.Fatalf("a divergent head with the same records took the cached shortcut: base=%+v", scan.Base)
	}
}

// Concern 1, end to end at the flush boundary. The liveHub's divergent head is refused, and
// no batch is sent.
func TestDivergentSameCountHeadIsRefusedByFlush(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	state := f.hub.state
	state.HistoryHead.Hash = strings.Repeat("0", len(state.HistoryHead.Hash))
	appendRecord(t, f, "after divergence")
	batches := len(f.hub.batchIDs)
	err := live.flushCanonical(ctx, "tok", f.rt, state, f.copy, f.item)
	if !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a divergent head must be refused as a conflict, got %v", err)
	}
	if len(f.hub.batchIDs) != batches {
		t.Fatal("a divergent head must send nothing")
	}
}

// Concern 2. A replacement that lands between the prefix proof and the parse must not be
// cached. The read reports the change, and the cache keeps its previous entry.
func TestMidReadReplacementDoesNotCacheMixedSnapshot(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 20)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := full.Heads[len(full.Heads)-1]
	before := live.scanCache[f.item.File]

	appendRecord(t, f, "one more before the replacement")
	live.scanHook = func() {
		// Replace the file between the prefix proof and the parse, keeping its size.
		raw, err := os.ReadFile(f.file)
		if err != nil {
			t.Fatal(err)
		}
		mutated := strings.Replace(string(raw), "message 0", "messagX 0", 1)
		if err := os.WriteFile(f.file, []byte(mutated), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { live.scanHook = nil }()
	_, err = live.readCanonicalScan(ctx, f.item, head)
	if !errors.Is(err, errSourceChanged) {
		t.Fatalf("a replacement during the read must be reported, got %v", err)
	}
	if !reflect.DeepEqual(live.scanCache[f.item.File], before) {
		t.Fatal("a mixed snapshot must not replace the cache")
	}
}

// Concern 2. A truncated source cannot satisfy the cached cut. The whole file is read.
func TestTruncatedSourceFallsBackToFullRead(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 20)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := full.Heads[len(full.Heads)-1]
	if err := os.WriteFile(f.file, []byte(claudeLine(t, f.item.Home, "user", "only")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err := live.readCanonicalScan(ctx, f.item, head)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Base != (lineage.Head{}) || len(scan.Lines) != 1 {
		t.Fatalf("a truncated source must be read from the start: base=%+v lines=%d", scan.Base, len(scan.Lines))
	}
}

// Concern 6. An incomplete native tail is not a complete transcript. FlushCanonical waits
// and sends nothing for it.
func TestIncompleteNativeTailWaits(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	// A record still being written: no newline yet.
	fh, err := os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(`{"type":"user"`); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	batches := len(f.hub.batchIDs)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatalf("an incomplete tail must wait, got %v", err)
	}
	if len(f.hub.batchIDs) != batches {
		t.Fatal("an incomplete tail must send nothing")
	}
}

// Concern 6. A liveHub behind the cached head cannot use the incremental transcript, because
// the records it needs are not in it. The whole file is read.
func TestHubBehindCacheFallsBackToFullRead(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 10)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	cachedHead := full.Heads[len(full.Heads)-1]
	behind := full.Heads[4]
	scan, err := live.readCanonicalScan(ctx, f.item, behind)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Base != (lineage.Head{}) || len(scan.Heads) != len(full.Heads) {
		t.Fatalf("a liveHub behind the cache must get the full transcript: base=%+v heads=%d cached=%+v", scan.Base, len(scan.Heads), cachedHead)
	}
}

// Concern 2, preserved behavior. A lost ACK after an incremental read replays the same
// batch, and the liveHub head reaches the local end once.
func TestIncrementalFlushLostAckReplaysSameTail(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	appendRecord(t, f, "first lost")
	appendRecord(t, f, "second lost")
	f.hub.loseAck = true
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item); err == nil {
		t.Fatal("the lost ACK must surface")
	}
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("replay after the lost ACK: %v", err)
	}
	if got := f.hub.state.HistoryHead.Records; got != 5 {
		t.Fatalf("head after replay = %d, want 5", got)
	}
	ids := f.hub.batchIDs
	if len(ids) < 2 || ids[len(ids)-1] != ids[len(ids)-2] {
		t.Fatalf("the replay must resend the same batch ID: %v", ids)
	}
}
