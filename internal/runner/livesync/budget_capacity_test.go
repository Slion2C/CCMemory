package livesync

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readCapacityBudget(t *testing.T, path string) budgetState {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state budgetState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func assertCapacityError(t *testing.T, ok bool, err error, requested, limit int64) {
	t.Helper()
	var capacity *BudgetCapacityError
	if ok || !errors.Is(err, ErrBudgetRequestTooLarge) || !errors.As(err, &capacity) {
		t.Fatalf("oversized request = %v, %v; want a capacity error", ok, err)
	}
	if capacity.Requested != requested || capacity.Limit != limit {
		t.Fatalf("capacity details = %+v; want requested=%d limit=%d", capacity, requested, limit)
	}
	if err.Error() != ErrBudgetRequestTooLarge.Error() {
		t.Fatalf("capacity error must expose only the stable error string: %q", err.Error())
	}
}

func TestBudgetCapacityOversizeDoesNotCreateWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	budget := BudgetStore{Path: path}
	start := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{start, start.Add(time.Hour), start.Add(48 * time.Hour)} {
		ok, err := budget.Reserve(at, 11, 10, time.Hour)
		assertCapacityError(t, ok, err, 11, 10)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a request that never fits must not create a window: %v", err)
		}
	}
	ok, err := budget.Reserve(start, 1, 0, time.Hour)
	assertCapacityError(t, ok, err, 1, 0)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("zero-capacity refusal created a budget file: %v", err)
	}
}

func TestBudgetCapacityOversizePreservesWindowAndLimitIncreaseRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	budget := BudgetStore{Path: path}
	start := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	if ok, err := budget.Reserve(start, 8, 10, time.Hour); err != nil || !ok {
		t.Fatalf("initial charge = %v, %v", ok, err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{start.Add(time.Minute), start.Add(2 * time.Hour)} {
		ok, err := budget.Reserve(at, 11, 10, time.Hour)
		assertCapacityError(t, ok, err, 11, 10)
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("oversized request rewrote the durable window: %q, %v", after, err)
		}
	}
	// Raising capacity, rather than passage of time, makes this same request fit.
	at := start.Add(2 * time.Hour)
	if ok, err := budget.Reserve(at, 11, 20, time.Hour); err != nil || !ok {
		t.Fatalf("same request after a capacity increase = %v, %v", ok, err)
	}
	if state := readCapacityBudget(t, path); state.Used != 11 || !state.WindowStart.Equal(at) {
		t.Fatalf("recovered window = %+v", state)
	}
}

func TestBudgetCapacityRemainingAllowanceRecoversNextWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	budget := BudgetStore{Path: path}
	start := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	if ok, err := budget.Reserve(start, 8, 10, time.Hour); err != nil || !ok {
		t.Fatalf("initial charge = %v, %v", ok, err)
	}
	if ok, err := budget.Reserve(start.Add(time.Minute), 3, 10, time.Hour); err != nil || ok {
		t.Fatalf("spent allowance must be transient false,nil: %v, %v", ok, err)
	}
	if state := readCapacityBudget(t, path); state.Used != 8 || !state.WindowStart.Equal(start) {
		t.Fatalf("refused charge changed spent bytes: %+v", state)
	}
	at := start.Add(time.Hour)
	if ok, err := budget.Reserve(at, 3, 10, time.Hour); err != nil || !ok {
		t.Fatalf("same request in the next window = %v, %v", ok, err)
	}
	if state := readCapacityBudget(t, path); state.Used != 3 || !state.WindowStart.Equal(at) {
		t.Fatalf("new window = %+v", state)
	}
}

func TestBudgetCapacityReducedLimitDoesNotForgiveSpentBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	budget := BudgetStore{Path: path}
	start := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	if ok, err := budget.Reserve(start, 8, 10, time.Hour); err != nil || !ok {
		t.Fatalf("initial charge = %v, %v", ok, err)
	}
	for _, n := range []int64{0, 1, 5} {
		if ok, err := budget.Reserve(start.Add(time.Minute), n, 5, time.Hour); err != nil || ok {
			t.Fatalf("lowered limit with %d requested must retain exhaustion: %v, %v", n, ok, err)
		}
		if state := readCapacityBudget(t, path); state.Used != 8 || !state.WindowStart.Equal(start) {
			t.Fatalf("reduced limit reset the current window: %+v", state)
		}
	}
	if ok, err := budget.Reserve(start.Add(time.Hour), 5, 5, time.Hour); err != nil || !ok {
		t.Fatalf("lowered capacity must recover at the real window boundary: %v, %v", ok, err)
	}
	if state := readCapacityBudget(t, path); state.Used != 5 {
		t.Fatalf("new lower-capacity window = %+v", state)
	}
}

func TestBudgetCapacityRejectsInvalidArgumentsWithoutWriting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		n, max int64
		window time.Duration
	}{
		{"negative-request", -1, 10, time.Hour},
		{"negative-limit", 1, -1, time.Hour},
		{"zero-window", 1, 10, 0},
		{"negative-window", 1, 10, -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "budget.json")
			ok, err := (BudgetStore{Path: path}).Reserve(t0, tc.n, tc.max, tc.window)
			if ok || err == nil || errors.Is(err, ErrBudgetRequestTooLarge) {
				t.Fatalf("invalid arguments must be distinct from a capacity refusal: %v, %v", ok, err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid arguments wrote the budget file: %v", err)
			}
		})
	}
}

func TestBudgetCapacityRejectsCorruptNegativeUsageEvenAfterExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	start := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	raw, err := json.Marshal(budgetState{WindowStart: start, Used: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{start, start.Add(2 * time.Hour)} {
		ok, err := (BudgetStore{Path: path}).Reserve(at, 1, 10, time.Hour)
		if ok || err == nil || errors.Is(err, ErrBudgetRequestTooLarge) {
			t.Fatalf("negative persisted usage must fail closed: %v, %v", ok, err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(raw, after) {
			t.Fatalf("corrupt budget was silently repaired/reset: %q, %v", after, err)
		}
	}
}

func TestBudgetCapacityAccountingDoesNotOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	budget := BudgetStore{Path: path}
	start := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	if ok, err := budget.Reserve(start, math.MaxInt64-1, math.MaxInt64, time.Hour); err != nil || !ok {
		t.Fatalf("large valid charge = %v, %v", ok, err)
	}
	if ok, err := budget.Reserve(start, 2, math.MaxInt64, time.Hour); err != nil || ok {
		t.Fatalf("overflowing addition must be refused without wrapping: %v, %v", ok, err)
	}
	if state := readCapacityBudget(t, path); state.Used != math.MaxInt64-1 {
		t.Fatalf("overflow refusal changed usage: %+v", state)
	}
	if ok, err := budget.Reserve(start, 1, math.MaxInt64, time.Hour); err != nil || !ok {
		t.Fatalf("exact remaining byte = %v, %v", ok, err)
	}
	if ok, err := budget.Reserve(start, 1, math.MaxInt64, time.Hour); err != nil || ok {
		t.Fatalf("full max-int budget must stay exhausted: %v, %v", ok, err)
	}
	if ok, err := budget.Reserve(start.Add(time.Hour), math.MaxInt64, math.MaxInt64, time.Hour); err != nil || !ok {
		t.Fatalf("full-size request after rollover = %v, %v", ok, err)
	}
	if state := readCapacityBudget(t, path); state.Used != math.MaxInt64 {
		t.Fatalf("max-int window = %+v", state)
	}
}
