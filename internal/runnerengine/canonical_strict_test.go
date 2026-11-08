package runnerengine

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// A same-size rewrite whose modification time is restored must still fail the strict prefix
// proof. The read reports ErrConflict, and the cache keeps its previous entry.
func TestCanonicalSameSizeRewriteWithRestoredTimeIsConflict(t *testing.T) {
	f := newPersistFixture(t, 20)
	live := f.liveFor(t)
	ctx := context.Background()
	scan, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := scan.Heads[len(scan.Heads)-1]
	before := live.scanCache[f.item.File]
	info, err := os.Stat(f.file)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := strings.Replace(string(raw), "message 0", "messagX 0", 1)
	if rewritten == string(raw) || len(rewritten) != len(raw) {
		t.Fatal("invalid rewrite fixture")
	}
	if err := os.WriteFile(f.file, []byte(rewritten), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f.file, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := live.readCanonicalScan(ctx, f.item, head); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("size/mtime shortcut must not trust rewritten acknowledged bytes: got %v", err)
	}
	if !reflect.DeepEqual(live.scanCache[f.item.File], before) {
		t.Fatal("a conflicting read must not change the cache")
	}
}

// Identical bytes rewritten with a new modification time are still the acknowledged prefix.
// The strict proof passes, so the read returns the same head with no records and no parse.
func TestMetadataOnlyRewriteKeepsTheAcknowledgedHead(t *testing.T) {
	f := newPersistFixture(t, 20)
	live := f.liveFor(t)
	ctx := context.Background()
	scan, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := scan.Heads[len(scan.Heads)-1]
	raw, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	reads := live.transcriptReads.Load()
	got, err := live.readCanonicalScan(ctx, f.item, head)
	if err != nil {
		t.Fatalf("a metadata-only rewrite of the same bytes must keep the head: %v", err)
	}
	if got.Base != head || len(got.Lines) != 0 || got.Heads[len(got.Heads)-1] != head {
		t.Fatalf("a metadata-only rewrite must return an empty tail at the head: base=%+v lines=%d", got.Base, len(got.Lines))
	}
	if live.transcriptReads.Load() != reads {
		t.Fatal("a metadata-only rewrite must not parse any record")
	}
}

// A source above the reader's 8 GiB cap is rejected from its size alone, before any parse.
// The file is truncated, so no record content is needed to classify its capacity.
func TestCanonicalOverCapRejectedBeforeParsing(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	fh, err := os.OpenFile(f.file, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = fh.Truncate(liveNativeSourceMaxBytes + 1)
	closeErr := fh.Close()
	if err != nil {
		t.Skipf("filesystem cannot create large source: %v", err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	_, err = live.readCanonicalScan(context.Background(), f.item, lineage.EmptyHead())
	if !errors.Is(err, livesync.ErrPrefixTooLarge) || live.transcriptReads.Load() != 0 {
		t.Fatalf("oversized source parsed before rejection: err=%v parses=%d", err, live.transcriptReads.Load())
	}
}
