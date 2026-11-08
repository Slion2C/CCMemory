package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// The native reader returns at most these bounds per window. The test checks the
// contract the caller sees, not the implementation constants.
const (
	testWindowMaxRecords   = 256
	testWindowMaxCanonical = 512 << 10
	testWindowMaxRaw       = 16 << 20
)

// decodeCounter counts every record the native reader decodes, including a lookahead
// record that is decoded and then discarded at a window limit.
type decodeCounter struct {
	sessions.TranscriptAdapter
	n *atomic.Int64
}

func (c decodeCounter) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	c.n.Add(1)
	return c.TranscriptAdapter.Decode(line)
}

// countDecodes makes the worker's Claude reader count decodes into n.
func countDecodes(live *LiveSync, n *atomic.Int64) {
	live.adapters = map[string]sessions.TranscriptAdapter{claude.Agent: decodeCounter{TranscriptAdapter: claude.Transcript{}, n: n}}
}

// assertWindowBounds checks one window against the reader contract. The window starts at
// the requested head and cut, keeps at most 256 records and 512 KiB of canonical text, and
// covers at most 16 MiB of raw native bytes.
func assertWindowBounds(t *testing.T, scan lineage.Transcript, from lineage.Head, fromOffset int64) {
	t.Helper()
	var canonical int64
	for _, line := range scan.Lines {
		canonical += int64(len(line))
	}
	if len(scan.Lines) > testWindowMaxRecords || canonical > testWindowMaxCanonical {
		t.Fatalf("window holds %d records and %d canonical bytes, want at most %d and %d", len(scan.Lines), canonical, testWindowMaxRecords, testWindowMaxCanonical)
	}
	if raw := scan.Cut.Offset - fromOffset; raw < 0 || raw > testWindowMaxRaw {
		t.Fatalf("window covers %d raw bytes, want at most %d", raw, testWindowMaxRaw)
	}
	if scan.Base != from || scan.Heads[0] != from || len(scan.Heads) != len(scan.Lines)+1 {
		t.Fatalf("window does not start at the requested head: base=%+v heads=%d lines=%d", scan.Base, len(scan.Heads), len(scan.Lines))
	}
}

// On a long history a scheduled read is a bounded window after the Hub head. Draining
// 3000 records takes several windows, and each window keeps its bounds. After five
// appends, a restarted worker decodes only those five records, because the persisted
// anchor lets it skip the acknowledged prefix without decoding it again.
func TestIncrementalCanonicalScanParsesOnlyNewRecords(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3000)
	live := f.liveFor(t)
	var drainDecodes atomic.Int64
	countDecodes(live, &drainDecodes)

	head, offset, windows := lineage.EmptyHead(), int64(0), 0
	for head.Records < 3000 {
		scan, err := live.readCanonicalScan(ctx, f.item, head)
		if err != nil {
			t.Fatalf("window after record %d: %v", head.Records, err)
		}
		assertWindowBounds(t, scan, head, offset)
		next := scan.Heads[len(scan.Heads)-1]
		if next.Records <= head.Records {
			t.Fatalf("window after record %d made no progress", head.Records)
		}
		if more := live.scanCache[f.item.File].more; more != (next.Records < 3000) {
			t.Fatalf("window ending at record %d reports more=%t", next.Records, more)
		}
		head, offset = next, scan.Cut.Offset
		windows++
	}
	if windows != 12 {
		t.Fatalf("draining 3000 records took %d windows, want 12 windows of at most 256 records", windows)
	}
	// Every record is decoded once. A window stopped by a limit also decodes its
	// lookahead record, which is discarded and read again by the next window.
	if got := drainDecodes.Load(); got != 3000+int64(windows-1) {
		t.Fatalf("draining decoded %d records, want 3000 records plus one lookahead per window boundary (%d)", got, 3000+windows-1)
	}
	local := readLocalScan(t, f.file)
	if head != local.Heads[len(local.Heads)-1] {
		t.Fatalf("the windowed chain %+v differs from the whole-file chain", head)
	}

	const added = 5
	for i := 0; i < added; i++ {
		appendRecord(t, f, fmt.Sprintf("new record %d", i))
	}
	// A restarted worker has no in-memory anchors. Only the persisted index can let it
	// skip the 3000 acknowledged records without decoding them.
	restarted := f.liveFor(t)
	var decodes atomic.Int64
	countDecodes(restarted, &decodes)
	reads := restarted.transcriptReads.Load()
	inc, err := restarted.readCanonicalScan(ctx, f.item, head)
	if err != nil {
		t.Fatal(err)
	}
	if inc.Base != head || len(inc.Lines) != added || len(inc.Heads) != added+1 {
		t.Fatalf("incremental window base=%+v lines=%d heads=%d, want the %d new records after the head", inc.Base, len(inc.Lines), len(inc.Heads), added)
	}
	if got := decodes.Load(); got != added {
		t.Fatalf("decoded %d records for %d new ones: the acknowledged prefix was decoded again", got, added)
	}
	if restarted.transcriptReads.Load() != reads+1 {
		t.Fatalf("a change must perform exactly one parse, got %d", restarted.transcriptReads.Load()-reads)
	}
}

// The flush sends only the new tail through the incremental transcript, and the liveHub's head
// advances to the local end. The batch covers the appended records and nothing before them.
func TestIncrementalFlushSendsOnlyTheNewTail(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	if got := f.hub.state.HistoryHead.Records; got != 3 {
		t.Fatalf("initial flush head = %d, want 3", got)
	}
	batches := len(f.hub.batchIDs)

	appendRecord(t, f, "first new")
	appendRecord(t, f, "second new")
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatalf("incremental flush: %v", err)
	}
	if got := f.hub.state.HistoryHead.Records; got != 5 {
		t.Fatalf("incremental flush head = %d, want 5", got)
	}
	if n := len(f.hub.batchIDs) - batches; n != 1 {
		t.Fatalf("the two new records must go in one batch, got %d", n)
	}
}

// An unchanged file still has its entire prefix hashed, but no records need
// decoding when the Hub is at the cached head. transcriptReads counts parses.
func TestUnchangedCanonicalScanParsesNothing(t *testing.T) {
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

// A rewritten acknowledged prefix can no longer reproduce the Hub head. The read reports
// ErrConflict and leaves the cache unchanged. The flush at that head sends nothing.
func TestRewrittenAcknowledgedPrefixIsConflictWithoutSend(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 20)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	head := f.hub.state.HistoryHead
	before := live.scanCache[f.item.File]
	batches := len(f.hub.batchIDs)

	var lines []string
	for i := 0; i < 25; i++ {
		lines = append(lines, claudeLine(t, f.item.Home, "user", strings.Repeat("rewritten ", i+1)))
	}
	if err := os.WriteFile(f.file, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := live.readCanonicalScan(ctx, f.item, head); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a rewritten acknowledged prefix must be ErrConflict, got %v", err)
	}
	if !reflect.DeepEqual(live.scanCache[f.item.File], before) {
		t.Fatal("a conflicting read must not change the cache")
	}
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("flush over a rewritten prefix must be ErrConflict, got %v", err)
	}
	if len(f.hub.batchIDs) != batches || f.hub.state.HistoryHead != head {
		t.Fatal("a rewritten prefix must send nothing and leave the Hub head unchanged")
	}
}

// A truncated source cannot reproduce the acknowledged head. The read reports ErrConflict,
// the cache is unchanged, and the flush sends nothing.
func TestTruncatedAcknowledgedSourceIsConflictWithoutSend(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 20)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	head := f.hub.state.HistoryHead
	before := live.scanCache[f.item.File]
	batches := len(f.hub.batchIDs)

	if err := os.WriteFile(f.file, []byte(claudeLine(t, f.item.Home, "user", "only")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := live.readCanonicalScan(ctx, f.item, head); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a truncated acknowledged source must be ErrConflict, got %v", err)
	}
	if !reflect.DeepEqual(live.scanCache[f.item.File], before) {
		t.Fatal("a conflicting read must not change the cache")
	}
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("flush over a truncated source must be ErrConflict, got %v", err)
	}
	if len(f.hub.batchIDs) != batches {
		t.Fatal("a truncated source must send nothing")
	}
}

// Concern 1. A head with the same record count but a different chain hash is not the
// cached head. It must not take the empty-tail shortcut, so the read reports ErrConflict
// and leaves the cache unchanged.
func TestDivergentSameCountHeadIsConflict(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 30)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := full.Heads[len(full.Heads)-1]
	before := live.scanCache[f.item.File]
	divergent := head
	divergent.Hash = strings.Repeat("0", len(head.Hash))
	if _, err := live.readCanonicalScan(ctx, f.item, divergent); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a divergent head with the same records must be ErrConflict, got %v", err)
	}
	if !reflect.DeepEqual(live.scanCache[f.item.File], before) {
		t.Fatal("a divergent head must not change the cache")
	}
}

// Concern 1, end to end at the flush boundary. The liveHub's divergent head is refused, and
// no batch is sent.
func TestDivergentSameCountHeadIsRefusedByFlush(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	before := live.scanCache[f.item.File]
	state := f.hub.state
	state.HistoryHead.Hash = strings.Repeat("0", len(state.HistoryHead.Hash))
	// flushCanonical refreshes authority before each scheduled unit. Divergence
	// must belong to the authoritative Hub, not only to an obsolete caller view.
	f.hub.state = state
	appendRecord(t, f, "after divergence")
	batches := len(f.hub.batchIDs)
	err := live.flushCanonical(ctx, "tok", f.rt, state, f.copy, f.item, 0)
	if !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a divergent head must be refused as a conflict, got %v", err)
	}
	if len(f.hub.batchIDs) != batches {
		t.Fatal("a divergent head must send nothing")
	}
	if !reflect.DeepEqual(live.scanCache[f.item.File], before) {
		t.Fatal("a refused divergent head must not change the cache")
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
	scan, err := live.readCanonicalScan(ctx, f.item, head)
	if err == nil {
		t.Fatalf("a replacement during the read took a shortcut: base=%+v", scan.Base)
	}
	if !errors.Is(err, errSourceChanged) && !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a replacement during the read must be ErrSourceChanged or ErrConflict, got %v", err)
	}
	if !reflect.DeepEqual(live.scanCache[f.item.File], before) {
		t.Fatal("a mixed snapshot must not replace the cache")
	}
}

// A Hub behind the cached head gets the records after it, not the full history. The
// window starts at the Hub head, so Base is that head and Heads and Lines hold only the tail.
func TestHubBehindCacheReturnsOnlyTheTail(t *testing.T) {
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
	if scan.Base != behind || scan.Heads[0] != behind {
		t.Fatalf("a Hub behind the cache must start its window at the Hub head: base=%+v heads[0]=%+v", scan.Base, scan.Heads[0])
	}
	if !reflect.DeepEqual(scan.Lines, full.Lines[4:]) {
		t.Fatalf("a Hub behind the cache must get only records 4..9: got %d lines", len(scan.Lines))
	}
	if len(scan.Heads) != len(full.Heads)-4 || scan.Heads[len(scan.Heads)-1] != cachedHead {
		t.Fatalf("tail heads = %d ending at %+v, want %d ending at the cached head", len(scan.Heads), scan.Heads[len(scan.Heads)-1], len(full.Heads)-4)
	}
}

// Concern 6. An incomplete native tail is not a complete transcript. FlushCanonical waits
// and sends nothing for it.
func TestIncompleteNativeTailWaits(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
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
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatalf("an incomplete tail must wait, got %v", err)
	}
	if len(f.hub.batchIDs) != batches {
		t.Fatal("an incomplete tail must send nothing")
	}
}

// Concern 2, preserved behavior. A lost ACK after an incremental read replays the same
// batch, and the liveHub head reaches the local end once.
func TestIncrementalFlushLostAckReplaysSameTail(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	appendRecord(t, f, "first lost")
	appendRecord(t, f, "second lost")
	f.hub.loseAck = true
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err == nil {
		t.Fatal("the lost ACK must surface")
	}
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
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
