package runnerengine

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

func TestCheckpointHistoryStreamKeepsWindowsAndExactFinalCut(t *testing.T) {
	f := newPersistFixture(t, 700)
	worker := f.liveFor(t)
	full := readLocalScan(t, f.file)
	digest, err := livesync.FileDigest(f.file)
	if err != nil {
		t.Fatal(err)
	}
	from := full.Heads[300]
	current := from
	rows, calls := 0, 0
	stats, err := streamCheckpointHistory(context.Background(), f.file, digest, worker.adapters[f.item.Agent], from, func(window lineage.Transcript) error {
		calls++
		if window.Base != current || window.Heads[0] != current || len(window.Lines) > 256 || len(window.Heads) != len(window.Lines)+1 || !window.Complete {
			t.Fatal("invalid bounded stream window")
		}
		for i, line := range window.Lines {
			if line != full.Lines[current.Records+int64(i)] {
				t.Fatal("stream changed canonical bytes")
			}
		}
		rows += len(window.Lines)
		current = window.Heads[len(window.Heads)-1]
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || rows != 400 || !stats.Complete || stats.Cut != full.Cut || stats.Head != full.Heads[len(full.Heads)-1] {
		t.Fatalf("stream finality differs: calls=%d rows=%d stats=%+v", calls, rows, stats)
	}
}

func TestCheckpointHistoryStreamChecksumAndHeadCheckedBeforeConsumer(t *testing.T) {
	f := newPersistFixture(t, 300)
	worker := f.liveFor(t)
	full := readLocalScan(t, f.file)
	digest, err := livesync.FileDigest(f.file)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	consume := func(lineage.Transcript) error { calls++; return nil }
	if _, err := streamCheckpointHistory(context.Background(), f.file, strings.Repeat("0", 64), worker.adapters[f.item.Agent], lineage.EmptyHead(), consume); !errors.Is(err, livesync.ErrObjectDigest) {
		t.Fatal(err)
	}
	bad := full.Heads[200]
	bad.Hash = strings.Repeat("0", 64)
	if _, err := streamCheckpointHistory(context.Background(), f.file, digest, worker.adapters[f.item.Agent], bad, consume); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("consumer saw unverified content or an unproven starting head")
	}
}

func TestCheckpointHistoryStreamIncompleteTailNeverConsumed(t *testing.T) {
	f := newPersistFixture(t, 300)
	worker := f.liveFor(t)
	fh, err := os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fh.WriteString(`{"unfinished":`)
	_ = fh.Close()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := livesync.FileDigest(f.file)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	if _, err := streamCheckpointHistory(context.Background(), f.file, digest, worker.adapters[f.item.Agent], lineage.EmptyHead(), func(lineage.Transcript) error { calls++; return nil }); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("partial final native record permitted a finalization upload")
	}
}

func TestCheckpointHistoryStreamMutationOrCancelReturnsNoFinalSummary(t *testing.T) {
	for _, mutate := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "mutate"}[mutate], func(t *testing.T) {
			f := newPersistFixture(t, 600)
			worker := f.liveFor(t)
			digest, err := livesync.FileDigest(f.file)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			stats, err := streamCheckpointHistory(ctx, f.file, digest, worker.adapters[f.item.Agent], lineage.EmptyHead(), func(lineage.Transcript) error {
				calls++
				if !mutate {
					cancel()
					return nil
				}
				fh, err := os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				_, err = fh.WriteString(claudeLine(t, f.item.CWD, "user", "external mutation") + "\n")
				_ = fh.Close()
				return err
			})
			if err == nil || stats != (lineage.TranscriptStats{}) || calls != 1 {
				t.Fatalf("partial stream manufactured finality: %+v calls=%d err=%v", stats, calls, err)
			}
			if !mutate && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if mutate && !errors.Is(err, errSourceChanged) {
				t.Fatal(err)
			}
		})
	}
}
