package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

func appendCapacityRecords(t *testing.T, path string, count int) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for i := 0; i < count; i++ {
		text := fmt.Sprintf("turn %d: %s", i, strings.Repeat("中文 quotes \" slash \\ <tag>&\t\n", 12))
		raw, err := json.Marshal(map[string]any{
			"type": "user", "message": map[string]any{"role": "user", "content": text},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(append(raw, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

// IDs are fixed-width hashes/random hex. Their contents do not affect JSON wire
// length, so these placeholders give the exact body size for a prefix of lines.
func capacityPrefixWireBytes(t *testing.T, state lineage.State, copy lineage.Copy, scan lineage.Transcript, count int64) int64 {
	t.Helper()
	start := state.HistoryHead.Records - scan.Base.Records
	q := lineage.Request{
		Version: lineage.Version, Action: "history.batch", RequestID: strings.Repeat("a", 32),
		LineageID: state.ID, Runtime: state.Lease.Runtime, Copy: copy, Claim: state.Lease.Claim,
		ExpectedHead: state.HistoryHead, ResultingHead: scan.Heads[start+count],
		Lines: scan.Lines[start : start+count], BatchID: strings.Repeat("b", 64),
	}
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	return int64(len(raw))
}

func TestCanonicalCapacitySplitsByEscapedWireWithoutLosingLines(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendCapacityRecords(t, file, 4)
	state := snapshotState(t, rec.inner, id)
	before := state.HistoryHead
	scan := readScan(t, file)
	copy := lineage.Copy{ID: state.Lease.CopyID}
	one := capacityPrefixWireBytes(t, state, copy, scan, 1)
	two := capacityPrefixWireBytes(t, state, copy, scan, 2)
	limit := one + (two-one)/2
	if one >= limit || limit >= two {
		t.Fatalf("fixture must place the wire cap strictly between one and two lines: %d, %d, %d", one, limit, two)
	}
	if one <= int64(len(scan.Lines[before.Records])) {
		t.Fatal("wire fixture must include envelope and JSON escaping overhead")
	}
	var plans []lineage.Request
	var charges []int64
	acks := 0
	hooks := &runner.CanonicalHooks{
		MaxRequestBytes: limit,
		Plan: func(q lineage.Request) error {
			plans = append(plans, q)
			return nil
		},
		Acked: func(lineage.Request) error { acks++; return nil },
	}
	if err := p.FlushCanonical(context.Background(), "token", state.Lease.Runtime, &state, copy, scan, func(n int64) error {
		charges = append(charges, n)
		return nil
	}, hooks); err != nil {
		t.Fatal(err)
	}
	if state.HistoryHead != scan.Heads[len(scan.Heads)-1] || len(plans) != 4 || len(charges) != 4 || acks != 4 {
		t.Fatalf("bounded flush did not reach the exact tail: head=%+v plans=%d charges=%d acks=%d", state.HistoryHead, len(plans), len(charges), acks)
	}
	var sent []string
	prev := before
	for i, q := range plans {
		wire, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(wire)) > limit || charges[i] != int64(len(wire)) {
			t.Fatalf("batch %d has wire=%d cap=%d charge=%d", i, len(wire), limit, charges[i])
		}
		if len(q.Lines) != 1 || q.ExpectedHead != prev {
			t.Fatalf("batch %d lost its exact complete-line chain: %+v", i, q)
		}
		prev = q.ResultingHead
		sent = append(sent, q.Lines...)
	}
	if !reflect.DeepEqual(sent, scan.Lines[before.Records:]) {
		t.Fatal("bounded batches omitted, truncated, duplicated or changed a canonical line")
	}
	var network []lineage.Request
	for _, q := range rec.actions {
		if q.Action == "history.batch" {
			network = append(network, q)
		}
	}
	if !reflect.DeepEqual(network, plans) {
		t.Fatal("the network must receive the exact requests accepted by Plan")
	}
}

func TestCanonicalCapacitySingleRecordRefusedBeforeAnyEffects(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendCapacityRecords(t, file, 1)
	state := snapshotState(t, rec.inner, id)
	before := state.HistoryHead
	scan := readScan(t, file)
	copy := lineage.Copy{ID: state.Lease.CopyID}
	minimum := capacityPrefixWireBytes(t, state, copy, scan, 1)
	plans, charges, acks := 0, 0, 0
	hooks := &runner.CanonicalHooks{
		MaxRequestBytes: minimum - 1,
		Plan:            func(lineage.Request) error { plans++; return nil },
		Acked:           func(lineage.Request) error { acks++; return nil },
	}
	err := p.FlushCanonical(context.Background(), "token", state.Lease.Runtime, &state, copy, scan, func(int64) error {
		charges++
		return nil
	}, hooks)
	var capacity *runner.CanonicalRequestLimitError
	if !errors.As(err, &capacity) || capacity.Size != minimum || capacity.Limit != minimum-1 {
		t.Fatalf("want exact minimum request capacity error (%d), got %+v (%v)", minimum, capacity, err)
	}
	if plans != 0 || charges != 0 || acks != 0 || len(rec.actions) != 0 || state.HistoryHead != before {
		t.Fatalf("fixed refusal had effects: plans=%d charges=%d acks=%d actions=%d head=%+v", plans, charges, acks, len(rec.actions), state.HistoryHead)
	}
}

func TestCanonicalCapacityChoosesLargestFittingPrefix(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendCapacityRecords(t, file, 7)
	state := snapshotState(t, rec.inner, id)
	scan := readScan(t, file)
	copy := lineage.Copy{ID: state.Lease.CopyID}
	three := capacityPrefixWireBytes(t, state, copy, scan, 3)
	four := capacityPrefixWireBytes(t, state, copy, scan, 4)
	limit := three + (four-three)/2
	var counts []int
	hooks := &runner.CanonicalHooks{
		MaxRequestBytes: limit,
		Plan: func(q lineage.Request) error {
			wire, err := json.Marshal(q)
			if err != nil || int64(len(wire)) > limit {
				t.Fatalf("planned oversized request: %d, %v", len(wire), err)
			}
			counts = append(counts, len(q.Lines))
			return nil
		},
	}
	if err := p.FlushCanonical(context.Background(), "token", state.Lease.Runtime, &state, copy, scan, nil, hooks); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(counts, []int{3, 3, 1}) || state.HistoryHead != scan.Heads[len(scan.Heads)-1] {
		t.Fatalf("must choose maximal complete prefixes, got %v head=%+v", counts, state.HistoryHead)
	}
}

func TestCanonicalCapacityZeroPreservesLegacyBatch(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendCapacityRecords(t, file, 4)
	state := snapshotState(t, rec.inner, id)
	scan := readScan(t, file)
	var counts []int
	hooks := &runner.CanonicalHooks{
		MaxRequestBytes: 0,
		Plan: func(q lineage.Request) error {
			counts = append(counts, len(q.Lines))
			return nil
		},
	}
	if err := p.FlushCanonical(context.Background(), "token", state.Lease.Runtime, &state, lineage.Copy{ID: state.Lease.CopyID}, scan, nil, hooks); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(counts, []int{4}) || state.HistoryHead != scan.Heads[len(scan.Heads)-1] {
		t.Fatalf("zero cap changed legacy batching: %v head=%+v", counts, state.HistoryHead)
	}
}
