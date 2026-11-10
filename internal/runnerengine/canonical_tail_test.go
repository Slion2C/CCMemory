package runnerengine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// A record that was half written is completed by the rest of its line. The retry after the
// completing append sends the completed record, and the liveHub head moves by exactly that record.
func TestIncompleteTailCompletesAfterAppend(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	line := claudeLine(t, f.item.Home, "user", "a record written in two steps")
	half := len(line) / 2
	fh, err := os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(line[:half]); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatalf("a half written record must wait: %v", err)
	}
	if got := f.hub.state.HistoryHead.Records; got != 3 {
		t.Fatalf("a half written record moved the head to %d", got)
	}

	fh, err = os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(line[half:] + "\n"); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatalf("the completed record must flush: %v", err)
	}
	if got := f.hub.state.HistoryHead.Records; got != 4 {
		t.Fatalf("head after completion = %d, want 4", got)
	}
}

// A file replaced at the same path between ticks is not the cached file, even when size and
// modification time are kept. The cached head is no longer reproduced, so the read reports a
// conflict and never takes the shortcut.
func TestReplacedFileAtSamePathIsNotShortcut(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 4)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := full.Heads[len(full.Heads)-1]
	before, err := os.Stat(f.file)
	if err != nil {
		t.Fatal(err)
	}

	// Same length, different bytes, written beside the file and renamed over it.
	raw, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	replaced := []byte(strings.Replace(string(raw), "message", "messagX", 1))
	tmp := filepath.Join(filepath.Dir(f.file), "replacement.tmp")
	if err := os.WriteFile(tmp, replaced, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, f.file); err != nil {
		t.Fatal(err)
	}
	scan, err := live.readCanonicalScan(ctx, f.item, head)
	// A changed prefix is reported as a conflict or a source change. A success would be the
	// cached shortcut over the replaced bytes, which must never happen.
	if err == nil {
		t.Fatalf("a replaced file took the cached shortcut: base=%+v", scan.Base)
	}
	if !errors.Is(err, lineage.ErrConflict) && !errors.Is(err, errSourceChanged) {
		t.Fatalf("a replaced file must be ErrConflict or ErrSourceChanged, got %v", err)
	}
}

// A rename over the path while a read is in progress is reported. Platforms that refuse to
// replace an open file cannot produce this case, so the test is skipped there.
func TestRenameDuringReadIsReported(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 20)
	live := f.liveFor(t)
	full, err := live.readCanonicalScan(ctx, f.item, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	head := full.Heads[len(full.Heads)-1]
	appendRecord(t, f, "one more before the rename")
	var renameErr error
	live.scanHook = func() {
		raw, err := os.ReadFile(f.file)
		if err != nil {
			renameErr = err
			return
		}
		tmp := filepath.Join(filepath.Dir(f.file), "rename.tmp")
		mutated := append([]byte(nil), raw...)
		mutated[len(mutated)/2] ^= 0x01
		if err := os.WriteFile(tmp, mutated, 0o600); err != nil {
			renameErr = err
			return
		}
		renameErr = os.Rename(tmp, f.file)
	}
	defer func() { live.scanHook = nil }()
	_, err = live.readCanonicalScan(ctx, f.item, head)
	if renameErr != nil {
		t.Skipf("this platform cannot replace a file that is open for reading: %v", renameErr)
	}
	if err == nil {
		t.Fatal("a rename during the read must not produce a transcript")
	}
	if !errors.Is(err, errSourceChanged) && !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a rename during the read must be ErrSourceChanged or ErrConflict: %v", err)
	}
}
