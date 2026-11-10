package runnerengine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Hourly credit is no longer granted. Migration keeps usage and negative
// service debt, but a historic positive grant cannot create fresh bandwidth.
func TestSchedLegacyPositiveCreditNeverMintsBudget(t *testing.T) {
	clk := &schedClock{schedT0}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "budget.json"), []byte(`{"windowStart":"2026-11-06T09:00:00Z","used":950}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, liveSchedFile), []byte(`{"version":1,"windowStart":"2026-11-06T09:00:00Z","windowSeq":1,"flows":[{"lineage":"A","channel":"canonical","deficit":786432,"grantSeq":1}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	l := newSchedWorker(dir, 1000, clk)
	w := newSchedWork()
	w.enqueue("A", "canonical", 100)
	schedPasses(t, l, w, clk, time.Second, 1, []string{"A"}, "canonical")
	if len(w.sent) != 0 || schedUsed(t, dir) != 950 {
		t.Fatal("legacy credit reset or exceeded current budget")
	}
	clk.at = schedT0.Add(time.Hour)
	schedPasses(t, l, w, clk, time.Second, 1, []string{"A"}, "canonical")
	if len(w.sent) != 1 || schedUsed(t, dir) != 100 {
		t.Fatal("fresh window did not resume the same packet")
	}
}

func TestSchedLegacyNegativeCreditRemainsServiceDebt(t *testing.T) {
	clk := &schedClock{schedT0}
	dir := t.TempDir()
	legacy := `{"version":1,"windowStart":"2026-11-06T09:00:00Z","windowSeq":1,"flows":[{"lineage":"A","channel":"canonical","deficit":-90000,"grantSeq":1},{"lineage":"B","channel":"canonical","deficit":0,"grantSeq":1}]}`
	if err := os.WriteFile(filepath.Join(dir, liveSchedFile), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	l := newSchedWorker(dir, 1<<20, clk)
	w := newSchedWork()
	w.enqueue("A", "canonical", 5000)
	w.enqueue("B", "canonical", 5000)
	schedPasses(t, l, w, clk, time.Second, 1, []string{"A", "B"}, "canonical")
	if len(w.sent) == 0 || w.sent[0].id.lineage != "B" {
		t.Fatalf("migration forgave previous excess: %+v", w.sent)
	}
	// Keep the migration input as an audit/recovery record; no destructive delete.
	if raw, err := os.ReadFile(filepath.Join(dir, liveSchedFile)); err != nil || string(raw) != legacy {
		t.Fatalf("legacy state altered: %v", err)
	}
}
