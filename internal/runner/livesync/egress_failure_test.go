package livesync

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEgressAtomicWriteFailureChangesNeitherBudgetNorService(t *testing.T) {
	s := EgressStore{Path: filepath.Join(t.TempDir(), "budget.json")}
	now := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	flow := FlowID{"A", "delta"}
	if _, ok, err := s.Select(now, 100, time.Hour, []FlowID{flow}); err != nil || !ok {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	original := egressWriteFile
	boom := errors.New("injected atomic write failure")
	egressWriteFile = func(string, []byte) error { return boom }
	t.Cleanup(func() { egressWriteFile = original })
	if ok, err := s.Reserve(now, 10, 100, time.Hour, flow); ok || !errors.Is(err, boom) {
		t.Fatalf("failed reservation allowed a send: %v %v", ok, err)
	}
	after, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("failure committed a partial budget/service transaction")
	}
	egressWriteFile = original
	if ok, err := s.Reserve(now, 10, 100, time.Hour, flow); !ok || err != nil {
		t.Fatalf("retry after failed transaction: %v %v", ok, err)
	}
}

func TestEgressNullOrIncompleteV2NeverResetsUsage(t *testing.T) {
	for _, raw := range []string{"null", `{"version":2}`, `{"version":2,"windowStart":"2026-11-06T01:00:00Z","used":10,"roots":null,"flows":{}}`} {
		t.Run(raw, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "budget.json")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
			if ok, err := (EgressStore{Path: path}).Reserve(now, 1, 100, time.Hour, FlowID{"A", "delta"}); ok || err == nil {
				t.Fatal("corrupt accounting became free usage")
			}
			if ok, err := (BudgetStore{Path: path}).Reserve(now, 1, 100, time.Hour); ok || err == nil {
				t.Fatal("compatibility reservation reset corrupt usage")
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != raw {
				t.Fatal("corrupt input overwritten")
			}
		})
	}
}
