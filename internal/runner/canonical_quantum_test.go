package runner_test

import (
	"context"
	"errors"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

func TestCanonicalQuantumPacksOnlyOneTurn(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		name := "fitting-prefix"
		if oversized {
			name = "indivisible-record-debt"
		}
		t.Run(name, func(t *testing.T) {
			p, _, id, file := deferredSetup(t)
			defer p.Close()
			appendCapacityRecords(t, file, 7)
			state := snapshotState(t, p.Transport.(*recordingTransport).inner, id)
			scan := readScan(t, file)
			copy := lineage.Copy{ID: state.Lease.CopyID}
			one := capacityPrefixWireBytes(t, state, copy, scan, 1)
			target := capacityPrefixWireBytes(t, state, copy, scan, 3)
			want := 3
			if oversized {
				target, want = one-1, 1
			}
			before := state.HistoryHead.Records
			calls := 0
			hooks := &runner.CanonicalHooks{
				MaxRequestBytes: 1 << 20, TargetRequestBytes: target, MaxBatches: 1,
				Plan: func(q lineage.Request) error {
					calls++
					if len(q.Lines) != want {
						t.Fatalf("batch has %d lines, want %d", len(q.Lines), want)
					}
					return nil
				},
			}
			if err := p.FlushCanonical(context.Background(), "token", state.Lease.Runtime, &state, copy, scan, nil, hooks); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || state.HistoryHead.Records != before+int64(want) {
				t.Fatalf("turn did not stop after its bounded batch: calls=%d records=%d", calls, state.HistoryHead.Records)
			}
		})
	}
}

func TestCanonicalQuantumDoesNotBypassHardCapacity(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendCapacityRecords(t, file, 2)
	state := snapshotState(t, rec.inner, id)
	scan := readScan(t, file)
	copy := lineage.Copy{ID: state.Lease.CopyID}
	one := capacityPrefixWireBytes(t, state, copy, scan, 1)
	hooks := &runner.CanonicalHooks{MaxRequestBytes: one - 1, TargetRequestBytes: 1, MaxBatches: 1}
	err := p.FlushCanonical(context.Background(), "token", state.Lease.Runtime, &state, copy, scan, nil, hooks)
	var capacity *runner.CanonicalRequestLimitError
	if !errors.As(err, &capacity) || capacity.Limit != one-1 || len(rec.actions) != 0 {
		t.Fatalf("hard capacity must still refuse without send: %v actions=%d", err, len(rec.actions))
	}
}
