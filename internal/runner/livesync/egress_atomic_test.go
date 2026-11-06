package livesync

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// egressTestPacket is the largest packet size used by the fairness fixtures.
const egressTestPacket = 10

// egressTestUsage decodes only the standard persisted fields and the v2 service extension.
type egressTestUsage struct {
	Version     int             `json:"version"`
	WindowStart time.Time       `json:"windowStart"`
	Used        int64           `json:"used"`
	Roots       json.RawMessage `json:"roots"`
	Flows       json.RawMessage `json:"flows"`
}

func egressTestPath(t *testing.T) string { return filepath.Join(t.TempDir(), "egress.json") }

func egressTestWrite(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func egressTestRaw(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func egressTestUsageOf(t *testing.T, path string) egressTestUsage {
	t.Helper()
	var u egressTestUsage
	if err := json.Unmarshal(egressTestRaw(t, path), &u); err != nil {
		t.Fatal(err)
	}
	return u
}

// egressTestServe runs one scheduler step: Select the head flow, then charge n bytes to it.
func egressTestServe(t *testing.T, s EgressStore, now time.Time, limit int64, window time.Duration, ready []FlowID, n int64) (FlowID, bool) {
	t.Helper()
	flow, ok, err := s.Select(now, limit, window, ready)
	if err != nil || !ok {
		t.Fatalf("Select = %v, %v, %v; want a ready flow", flow, ok, err)
	}
	ok, err = s.Reserve(now, n, limit, window, flow)
	if err != nil {
		t.Fatalf("Reserve(%+v) error: %v", flow, err)
	}
	return flow, ok
}

// egressTestSpread returns the largest minus the smallest value.
func egressTestSpread(vals ...int64) int64 {
	lo, hi := vals[0], vals[0]
	for _, v := range vals[1:] {
		if v < lo {
			lo = v
		}
		if v > hi {
			hi = v
		}
	}
	return hi - lo
}

// Two-level min-service selection: the root (lineage) with the least service
// goes first, then the least-served channel inside it. With fixed ready flows,
// the service gap between roots, and between channels of one root, stays within
// one packet at every step, whatever the channel counts are.
func TestEgressRootFairnessIgnoresChannelCount(t *testing.T) {
	s := EgressStore{Path: egressTestPath(t)}
	ready := []FlowID{
		{Lineage: "root-a", Channel: "a1"},
		{Lineage: "root-b", Channel: "b1"},
		{Lineage: "root-b", Channel: "b2"},
		{Lineage: "root-b", Channel: "b3"},
		{Lineage: "root-b", Channel: "b4"},
		{Lineage: "root-b", Channel: "b5"},
		{Lineage: "root-c", Channel: "c1"},
		{Lineage: "root-c", Channel: "c2"},
	}
	sizes := []int64{3, 7, egressTestPacket}
	root := map[string]int64{}
	channel := map[FlowID]int64{}
	for step := 0; step < 240; step++ {
		n := sizes[step%len(sizes)]
		flow, ok := egressTestServe(t, s, t0, 1<<40, time.Hour, ready, n)
		if !ok {
			t.Fatalf("step %d: budget refused a request that fits", step)
		}
		root[flow.Lineage] += n
		channel[flow] += n
		if got := egressTestSpread(root["root-a"], root["root-b"], root["root-c"]); got > egressTestPacket {
			t.Fatalf("step %d: root service %v differs by %d, more than one packet", step, root, got)
		}
		var inRoot []int64
		for _, f := range ready {
			if f.Lineage == flow.Lineage {
				inRoot = append(inRoot, channel[f])
			}
		}
		if got := egressTestSpread(inRoot...); got > egressTestPacket {
			t.Fatalf("step %d: channels of %s differ by %d, more than one packet", step, flow.Lineage, got)
		}
	}
}

// Usage is one persisted window. Restart, a backwards clock and a lower limit
// must not reset it. Only reaching the window boundary may start a new window.
func TestEgressUsageSurvivesRestartWindowRollBackwardsClockAndLimitDecrease(t *testing.T) {
	path := egressTestPath(t)
	flow := FlowID{Lineage: "root-a", Channel: "a1"}
	const win = time.Hour
	if ok, err := (EgressStore{Path: path}).Reserve(t0, 60, 100, win, flow); err != nil || !ok {
		t.Fatalf("initial charge = %v, %v", ok, err)
	}
	// A new store value stands in for a restarted process.
	s := EgressStore{Path: path}
	if ok, err := s.Reserve(t0.Add(time.Minute), 50, 100, win, flow); err != nil || ok {
		t.Fatalf("restart forgot spent bytes: %v, %v", ok, err)
	}
	if ok, err := s.Reserve(t0.Add(time.Minute), 40, 100, win, flow); err != nil || !ok {
		t.Fatalf("remaining allowance after restart = %v, %v", ok, err)
	}
	// A clock that moves backwards must not open a fresh window.
	if ok, err := s.Reserve(t0.Add(-time.Hour), 1, 100, win, flow); ok {
		t.Fatalf("backwards clock granted bytes (err %v)", err)
	}
	// A lower limit keeps the 100 spent bytes instead of resetting them.
	if ok, err := s.Reserve(t0.Add(2*time.Minute), 1, 50, win, flow); err != nil || ok {
		t.Fatalf("reduced limit granted bytes: %v, %v", ok, err)
	}
	if u := egressTestUsageOf(t, path); u.Used != 100 || !u.WindowStart.Equal(t0) {
		t.Fatalf("after clock and limit checks usage = %+v; want used 100 in window %v", u, t0)
	}
	// At the boundary the old window expires and the new one starts at the roll time.
	roll := t0.Add(win)
	if ok, err := s.Reserve(roll, 30, 100, win, flow); err != nil || !ok {
		t.Fatalf("window roll = %v, %v", ok, err)
	}
	if u := egressTestUsageOf(t, path); u.Used != 30 || !u.WindowStart.Equal(roll) {
		t.Fatalf("rolled usage = %+v; want used 30 in window %v", u, roll)
	}
}

// An old BudgetStore file (no version) carries its usage forward. A legacy
// scheduler negative deficit defers its flow. Its last-served time and positive
// credit are ignored.
func TestEgressMigrationImportsOldUsageAndLegacyDebtOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "egress.json")
	legacy := filepath.Join(dir, "scheduler.json")
	// Old budget file: 8 of 10 bytes already spent in this window.
	egressTestWrite(t, path, map[string]any{"windowStart": t0, "used": 8})
	// root-a is 10 bytes over its share (negative deficit). root-b holds positive
	// credit 50, which must be ignored rather than read as debt.
	egressTestWrite(t, legacy, map[string]any{
		"version": 1, "windowStart": t0, "windowSeq": 1,
		"last": map[string]any{"lineage": "root-a", "channel": "a1"},
		"flows": []map[string]any{
			{"lineage": "root-a", "channel": "a1", "deficit": -10, "grantSeq": 1},
			{"lineage": "root-b", "channel": "b1", "deficit": 50, "grantSeq": 0},
		},
	})
	s := EgressStore{Path: path, LegacySchedulerPath: legacy}
	ready := []FlowID{{Lineage: "root-a", Channel: "a1"}, {Lineage: "root-b", Channel: "b1"}}
	now := t0.Add(time.Minute)
	if ok, err := s.Reserve(now, 3, 10, time.Hour, ready[1]); err != nil || ok {
		t.Fatalf("old usage 8 plus request 3 must not fit 10: %v, %v", ok, err)
	}
	flow, ok, err := s.Select(now, 10, time.Hour, ready)
	if err != nil || !ok || flow != ready[1] {
		t.Fatalf("legacy debt must defer root-a and ignore its credit: got %v, %v, %v", flow, ok, err)
	}
	if ok, err := s.Reserve(now, 2, 10, time.Hour, ready[1]); err != nil || !ok {
		t.Fatalf("remaining old allowance = %v, %v", ok, err)
	}
	if u := egressTestUsageOf(t, path); u.Version != 2 || u.Used != 10 || !u.WindowStart.Equal(t0) {
		t.Fatalf("migrated usage = %+v; want version 2, used 10, window %v", u, t0)
	}
}

// A request above capacity returns BudgetCapacityError and leaves the store
// file absent or byte-identical, in any window.
func TestEgressOversizedReservationReturnsTypedErrorWithoutMutation(t *testing.T) {
	path := egressTestPath(t)
	s := EgressStore{Path: path}
	flow := FlowID{Lineage: "root-a", Channel: "a1"}
	for _, at := range []time.Time{t0, t0.Add(time.Hour), t0.Add(48 * time.Hour)} {
		ok, err := s.Reserve(at, 11, 10, time.Hour, flow)
		var capErr *BudgetCapacityError
		if ok || !errors.Is(err, ErrBudgetRequestTooLarge) || !errors.As(err, &capErr) || capErr.Requested != 11 || capErr.Limit != 10 {
			t.Fatalf("oversized reservation at %v = %v, %v; want BudgetCapacityError{11, 10}", at, ok, err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("oversized reservation created the store file: %v", err)
		}
	}
	if ok, err := s.Reserve(t0, 8, 10, time.Hour, flow); err != nil || !ok {
		t.Fatalf("initial charge = %v, %v", ok, err)
	}
	before := egressTestRaw(t, path)
	ok, err := s.Reserve(t0.Add(2*time.Minute), 11, 10, time.Hour, flow)
	if ok || !errors.Is(err, ErrBudgetRequestTooLarge) {
		t.Fatalf("oversized reservation with existing usage = %v, %v", ok, err)
	}
	if after := egressTestRaw(t, path); !bytes.Equal(before, after) {
		t.Fatalf("oversized reservation rewrote the store: %q -> %q", before, after)
	}
}

// A refused window grants no share. The flow that was refused stays first in
// line, and it is charged normally after the window rolls.
func TestEgressBudgetRefusalKeepsProtectedFlowForNextWindow(t *testing.T) {
	s := EgressStore{Path: egressTestPath(t)}
	ready := []FlowID{{Lineage: "root-a", Channel: "a1"}, {Lineage: "root-b", Channel: "b1"}, {Lineage: "root-c", Channel: "c1"}}
	const limit, win = 10, time.Hour
	head, ok, err := s.Select(t0, limit, win, ready)
	if err != nil || !ok {
		t.Fatalf("first Select = %v, %v, %v", head, ok, err)
	}
	if ok, err := s.Reserve(t0, 10, limit, win, head); err != nil || !ok {
		t.Fatalf("filling the window = %v, %v", ok, err)
	}
	// The window is spent. The next flow in line is refused, and so is every flow.
	protected, ok, err := s.Select(t0, limit, win, ready)
	if err != nil || !ok || protected == head {
		t.Fatalf("Select while spent = %v, %v, %v; want a flow other than %v", protected, ok, err, head)
	}
	// The protected flow is refused first, as it would be on a real send. Refusing
	// the already-charged head first would protect the wrong flow.
	order := []FlowID{protected}
	for _, flow := range ready {
		if flow != protected {
			order = append(order, flow)
		}
	}
	granted := 0
	for _, flow := range order {
		ok, err := s.Reserve(t0, 10, limit, win, flow)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			granted++
		}
	}
	if granted != 0 {
		t.Fatalf("spent window granted %d independent shares", granted)
	}
	if u := egressTestUsageOf(t, s.Path); u.Used != 10 {
		t.Fatalf("refusals changed usage: %+v", u)
	}
	next := t0.Add(time.Hour)
	if flow, ok, err := s.Select(next, limit, win, ready); err != nil || !ok || flow != protected {
		t.Fatalf("next-window head = %v, %v, %v; want protected %v", flow, ok, err, protected)
	}
	if ok, err := s.Reserve(next, 10, limit, win, protected); err != nil || !ok {
		t.Fatalf("protected flow in next window = %v, %v", ok, err)
	}
	if u := egressTestUsageOf(t, s.Path); u.Used != 10 || !u.WindowStart.Equal(next) {
		t.Fatalf("next-window usage = %+v; want used 10 in window %v", u, next)
	}
}

// The generic BudgetStore rewrites a v2 file without dropping its per-root and
// per-flow service state, in the same window or after a window roll.
func TestEgressBudgetStorePreservesV2ServiceExtension(t *testing.T) {
	path := egressTestPath(t)
	// Literal JSON in the store's struct field order, so an unchanged rewrite reproduces these bytes.
	wantRoots := []byte(`{"root-a":{"service":5,"floor":0,"active":true,"lastChannel":"a1"}}`)
	wantFlows := []byte(`{"root-a\u0000a1":{"flow":{"lineage":"root-a","channel":"a1"},"service":5,"active":true}}`)
	egressTestWrite(t, path, map[string]any{"version": 2, "windowStart": t0, "used": 5, "roots": json.RawMessage(wantRoots), "flows": json.RawMessage(wantFlows)})
	b := BudgetStore{Path: path}
	check := func(label string, used int64, start time.Time) {
		t.Helper()
		u := egressTestUsageOf(t, path)
		if u.Version != 2 || u.Used != used || !u.WindowStart.Equal(start) || !bytes.Equal(u.Roots, wantRoots) || !bytes.Equal(u.Flows, wantFlows) {
			t.Fatalf("%s: stored %+v; want version 2, used %d, window %v, roots %s, flows %s", label, u, used, start, wantRoots, wantFlows)
		}
	}
	if ok, err := b.Reserve(t0.Add(time.Minute), 3, 10, time.Hour); err != nil || !ok {
		t.Fatalf("same-window charge = %v, %v", ok, err)
	}
	check("same window", 8, t0)
	if ok, err := b.Reserve(t0.Add(time.Hour), 4, 10, time.Hour); err != nil || !ok {
		t.Fatalf("window-roll charge = %v, %v", ok, err)
	}
	check("window roll", 4, t0.Add(time.Hour))
}

// An unknown version or damaged JSON fails closed in both stores. The file is
// neither reset nor rewritten.
func TestEgressFailsClosedOnUnknownVersionAndCorruptState(t *testing.T) {
	flow := FlowID{Lineage: "root-a", Channel: "a1"}
	for name, raw := range map[string]string{
		"unknown-version": `{"version":3,"windowStart":"2026-11-03T10:00:00Z","used":0}`,
		"corrupt-json":    `{"version":2,`,
	} {
		t.Run(name, func(t *testing.T) {
			path := egressTestPath(t)
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			s := EgressStore{Path: path}
			if head, ok, err := s.Select(t0, 10, time.Hour, []FlowID{flow}); err == nil || ok {
				t.Fatalf("Select = %v, %v, %v; want an error", head, ok, err)
			}
			if ok, err := s.Reserve(t0, 1, 10, time.Hour, flow); ok || err == nil {
				t.Fatalf("Reserve = %v, %v; want an error", ok, err)
			}
			if ok, err := (BudgetStore{Path: path}).Reserve(t0, 1, 10, time.Hour); ok || err == nil {
				t.Fatalf("BudgetStore.Reserve = %v, %v; want an error", ok, err)
			}
			if got := egressTestRaw(t, path); string(got) != raw {
				t.Fatalf("damaged state was rewritten: %q", got)
			}
		})
	}
}
