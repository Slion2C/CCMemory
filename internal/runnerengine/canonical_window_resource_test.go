package runnerengine

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

const (
	// largeSourceEnv gates the test. It writes and reads about 520 MiB of native JSONL in
	// the temp directory, so it never runs by default and is not controlled by -short.
	largeSourceEnv = "AGENTREPO_LARGE_SOURCE_TEST"
	// largeSourceRecords times largeSourcePadding is above the 512 MiB verification limit.
	largeSourceRecords = 520
	// largeSourcePadding is the raw metadata each record carries. The reader skips the
	// field, so the canonical text of every record stays short.
	largeSourcePadding = 1 << 20
	// largeSourceFirstWindow is the record count of the first window. A 16 MiB raw section
	// fits 15 complete 1 MiB records, and the 16th would exceed the section.
	largeSourceFirstWindow = 15
	// largeSourceAllocBudget bounds the Go heap that one first-window read allocates. It is
	// 8 times the 16 MiB raw section, far below the 520 MiB source, so a read that scaled
	// with the file would fail. The production record reader grows each 1 MiB record by
	// append and feeds a 16 MiB buffer, so the measured first window is about 6 times the
	// raw section. A 96 MiB budget was too tight for that measured behavior.
	largeSourceAllocBudget = 128 << 20
)

// TestCanonicalWindowLargeSourceStaysBounded reads a valid native transcript larger than
// 512 MiB through the production canonical reader. The first window keeps its record, byte
// and raw bounds, and the heap it allocates stays far below the file size. Streaming the
// whole file afterwards confirms that every record is valid, so the window is not a
// prefix of a broken file.
func TestCanonicalWindowLargeSourceStaysBounded(t *testing.T) {
	if os.Getenv(largeSourceEnv) != "1" {
		t.Skipf("set %s=1 to write and read a >512 MiB native source", largeSourceEnv)
	}
	ctx := context.Background()
	f := newPersistFixture(t, 0)
	writeLargeNativeSource(t, f)
	size := mustSize(t, f.file)
	if size <= 512<<20 {
		t.Fatalf("fixture is %d bytes, want more than 512 MiB", size)
	}

	live := f.liveFor(t)
	var decodes atomic.Int64
	countDecodes(live, &decodes)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	scan, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("first window of the large source: %v", err)
	}
	allocated := after.TotalAlloc - before.TotalAlloc

	assertWindowBounds(t, scan, lineage.EmptyHead(), 0)
	if len(scan.Lines) != largeSourceFirstWindow {
		t.Fatalf("first window kept %d records, want %d: the 16 MiB raw section holds that many 1 MiB records", len(scan.Lines), largeSourceFirstWindow)
	}
	cache := live.scanCache[f.item.File]
	if !cache.more {
		t.Fatal("a window that stops at the raw section cap must report more")
	}
	if cache.size != size {
		t.Fatalf("window observed %d bytes, the source has %d", cache.size, size)
	}
	if got := decodes.Load(); got > int64(len(scan.Lines))+1 {
		t.Fatalf("first window decoded %d records for %d kept: more than one lookahead", got, len(scan.Lines))
	}
	t.Logf("first window: records=%d raw=%d bytes decodes=%d total_alloc=%d bytes (budget %d)", len(scan.Lines), scan.Cut.Offset, decodes.Load(), allocated, int64(largeSourceAllocBudget))

	src, err := os.Open(f.file)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := lineage.ReadTranscriptStats(ctx, src, claude.Transcript{})
	closeErr := src.Close()
	if err != nil {
		t.Fatalf("stream the whole source: %v", err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if !stats.Complete || stats.Head.Records != largeSourceRecords || stats.Cut.Offset != size {
		t.Fatalf("whole-source stats = %+v, want %d complete records covering %d bytes", stats, largeSourceRecords, size)
	}
	t.Logf("whole source: %d records, %d bytes, complete=%t", stats.Head.Records, stats.Cut.Offset, stats.Complete)
	// Exercise the actual freeze, cut derivation, adoption verifier and ledger
	// prefix path beyond the old 512 MiB boundary, with no network/model.
	r := runner.ProtocolReceipt{LineageID: f.hub.state.ID, Copy: f.copy, Claim: f.hub.state.Lease.Claim}
	cp, err := live.protocol.Capture(ctx, r, "live")
	if err != nil {
		t.Fatalf("streamed large capture: %v", err)
	}
	if cp.NativeCut != stats.Cut || cp.CoversThrough != stats.Head || cp.Recoverability != "partial" {
		t.Fatal("large capture lost its exact cut or claimed recovery")
	}
	manifest, valid, err := live.verifyCheckpoint(ctx, cp, f.item)
	if err != nil || !valid {
		t.Fatalf("large frozen package validation: valid=%v err=%v", valid, err)
	}
	ledger, err := live.baselineLedger(ctx, f.hub.state.ID, cp, manifest, f.item)
	if err != nil {
		t.Fatalf("large baseline ledger: %v", err)
	}
	input, err := live.deltaInput(ctx, f.item, ledger)
	if err != nil {
		t.Fatalf("large acknowledged prefix input: %v", err)
	}
	if ledger.Offset != size || input.PrefixSHA256 != ledger.PrefixSHA256 || livesync.PlanDelta(ledger, input).Kind != livesync.DecisionNone {
		t.Fatal("large prefix did not remain a stable verified baseline")
	}
	t.Logf("large capture/verified package/ledger/prefix: offset=%d checkpoint=%s", ledger.Offset, cp.ID)

	if allocated > largeSourceAllocBudget {
		t.Fatalf("first window allocated %d MiB for a %d MiB source, want under %d MiB", allocated>>20, size>>20, largeSourceAllocBudget>>20)
	}
}

// writeLargeNativeSource streams largeSourceRecords valid Claude records into the native file.
// Each record carries largeSourcePadding bytes in a field the reader skips. The writer reuses
// one padding buffer and a bufio writer, so it never holds the whole source in memory.
func writeLargeNativeSource(t *testing.T, f persistFixture) {
	t.Helper()
	fh, err := os.Create(f.file)
	if err != nil {
		t.Fatal(err)
	}
	// bufio.Writer keeps its first error and reports it from Flush, so the individual
	// writes below need no per-call check.
	w := bufio.NewWriterSize(fh, 1<<20)
	pad := bytes.Repeat([]byte{'x'}, largeSourcePadding)
	cwd := filepath.Join(f.item.Home, "work")
	for i := 0; i < largeSourceRecords; i++ {
		line := claudeLine(t, cwd, "user", fmt.Sprintf("short large record %03d", i))
		// claudeLine is one JSON object. Insert the padding field before its closing brace.
		_, _ = w.WriteString(line[:len(line)-1])
		_, _ = w.WriteString(`,"native_padding_for_test":"`)
		_, _ = w.Write(pad)
		_, _ = w.WriteString("\"}\n")
	}
	if err := w.Flush(); err != nil {
		_ = fh.Close()
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
}
