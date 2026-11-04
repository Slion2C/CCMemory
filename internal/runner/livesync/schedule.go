package livesync

import "time"

// DefaultDeltaInterval is the quiet period before a changed source is uploaded.
const DefaultDeltaInterval = 60 * time.Second

// Debounce decides when a changed source is due. A change is uploaded after
// Quiet has passed since the last change. MaxWait bounds starvation: a source
// that never stops changing still uploads once MaxWait has passed since the
// last upload.
type Debounce struct {
	Quiet   time.Duration
	MaxWait time.Duration
}

// NewDebounce returns the default policy for an interval. A zero or negative
// interval selects DefaultDeltaInterval.
func NewDebounce(interval time.Duration) Debounce {
	if interval <= 0 {
		interval = DefaultDeltaInterval
	}
	return Debounce{Quiet: interval, MaxWait: 5 * interval}
}

// Due reports whether work should run now. changedAt is the last time the
// source was seen to change; zero means it is clean. lastSent is the last
// successful upload; zero means none has happened yet.
func (d Debounce) Due(now, changedAt, lastSent time.Time) bool {
	if changedAt.IsZero() {
		return false
	}
	if now.Sub(changedAt) >= d.Quiet {
		return true
	}
	return !lastSent.IsZero() && now.Sub(lastSent) >= d.MaxWait
}

// ByteBudget limits uploaded bytes per window. It is kept in memory, so a
// restart starts a new window. A caller that restarts repeatedly can exceed the
// budget, and the Hub-side quota remains the hard limit.
type ByteBudget struct {
	Max    int64
	Window time.Duration

	start time.Time
	used  int64
}

// Reserve charges n bytes to the window containing now. It reports false and
// charges nothing when the charge would exceed Max.
func (b *ByteBudget) Reserve(now time.Time, n int64) bool {
	if b.start.IsZero() || now.Sub(b.start) >= b.Window {
		b.start = now
		b.used = 0
	}
	if n < 0 || b.used+n > b.Max {
		return false
	}
	b.used += n
	return true
}
