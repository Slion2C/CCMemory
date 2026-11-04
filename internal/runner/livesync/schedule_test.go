package livesync

import (
	"testing"
	"time"
)

func TestDebounceWaitsForQuietPeriod(t *testing.T) {
	d := NewDebounce(0)
	if d.Quiet != DefaultDeltaInterval {
		t.Fatalf("default quiet period = %s", d.Quiet)
	}
	if d.Due(t0, time.Time{}, time.Time{}) {
		t.Fatal("a clean source must never be due")
	}
	changed := t0
	if d.Due(changed.Add(30*time.Second), changed, time.Time{}) {
		t.Fatal("a source changed 30s ago must still be debounced")
	}
	if !d.Due(changed.Add(60*time.Second), changed, time.Time{}) {
		t.Fatal("a source quiet for the interval must be due")
	}
}

func TestDebounceMaxWaitStopsStarvation(t *testing.T) {
	d := NewDebounce(time.Minute)
	lastSent := t0
	// The source keeps changing every 10s, so it is never quiet for a minute.
	now := t0.Add(4 * time.Minute)
	changedAt := now.Add(-10 * time.Second)
	if d.Due(now, changedAt, lastSent) {
		t.Fatal("before MaxWait a busy source must keep waiting")
	}
	now = t0.Add(5 * time.Minute)
	changedAt = now.Add(-10 * time.Second)
	if !d.Due(now, changedAt, lastSent) {
		t.Fatal("after MaxWait a busy source must upload")
	}
}

func TestByteBudgetEnforcesWindowLimit(t *testing.T) {
	b := &ByteBudget{Max: 100, Window: time.Hour}
	if !b.Reserve(t0, 60) {
		t.Fatal("first charge within budget must pass")
	}
	if b.Reserve(t0.Add(time.Minute), 50) {
		t.Fatal("charge over the hourly budget must be refused")
	}
	if !b.Reserve(t0.Add(time.Minute), 40) {
		t.Fatal("remaining budget must still be usable")
	}
	if !b.Reserve(t0.Add(time.Hour), 100) {
		t.Fatal("a new window must reset the budget")
	}
	if b.Reserve(t0.Add(time.Hour), -1) {
		t.Fatal("negative charges must be refused")
	}
}
