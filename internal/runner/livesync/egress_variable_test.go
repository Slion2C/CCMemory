package livesync

import (
	"path/filepath"
	"testing"
	"time"
)

func TestEgressVariablePacketServiceSpanStaysWithinLargestPacket(t *testing.T) {
	store := EgressStore{Path: filepath.Join(t.TempDir(), "budget.json")}
	ready := []FlowID{{"A", "canonical"}, {"A", "delta"}, {"A", "projection"}, {"B", "canonical"}, {"C", "delta"}, {"C", "projection"}}
	now := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	root := map[string]int64{"A": 0, "B": 0, "C": 0}
	leaves := map[FlowID]int64{}
	const largest int64 = 65536
	for step := 0; step < 300; step++ {
		flow, ok, err := store.Select(now, 1<<30, time.Hour, ready)
		if err != nil || !ok {
			t.Fatal(err)
		}
		n := int64((step*7919+len(flow.Channel)*2017)%int(largest)) + 1
		if ok, err := store.Reserve(now, n, 1<<30, time.Hour, flow); err != nil || !ok {
			t.Fatal(err)
		}
		root[flow.Lineage] += n
		leaves[flow] += n
		for _, a := range ready {
			for _, b := range ready {
				if root[a.Lineage]-root[b.Lineage] > largest {
					t.Fatalf("root span grew beyond one packet: %v", root)
				}
				if a.Lineage == b.Lineage && leaves[a]-leaves[b] > largest {
					t.Fatalf("channel span grew beyond one packet: %v", leaves)
				}
			}
		}
	}
}

func TestEgressRejoiningFlowHasNoUnboundedIdleCatchup(t *testing.T) {
	store := EgressStore{Path: filepath.Join(t.TempDir(), "budget.json")}
	now := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	a, b := FlowID{"A", "delta"}, FlowID{"B", "delta"}
	for i := 0; i < 4; i++ {
		f, _, err := store.Select(now, 1<<20, time.Hour, []FlowID{a, b})
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := store.Reserve(now, 100, 1<<20, time.Hour, f); err != nil || !ok {
			t.Fatal(err)
		}
	}
	for i := 0; i < 20; i++ {
		f, _, err := store.Select(now, 1<<20, time.Hour, []FlowID{a})
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := store.Reserve(now, 100, 1<<20, time.Hour, f); err != nil || !ok {
			t.Fatal(err)
		}
	}
	first, _, err := store.Select(now, 1<<20, time.Hour, []FlowID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if first != b {
		t.Fatalf("rejoining peer was not eligible: %+v", first)
	}
	if ok, err := store.Reserve(now, 100, 1<<20, time.Hour, first); err != nil || !ok {
		t.Fatal(err)
	}
	next, _, err := store.Select(now, 1<<20, time.Hour, []FlowID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if next != a {
		t.Fatal("inactive peer accumulated many packets of catch-up credit")
	}
}
