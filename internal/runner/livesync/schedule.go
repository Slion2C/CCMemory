package livesync

import "time"

const (
	// DefaultDeltaInterval is the quiet period before a changed source is uploaded as a delta.
	DefaultDeltaInterval = 60 * time.Second
	// DefaultProjectionQuiet is the quiet period before projected text is sent.
	// Projection is near real time and does not wait for the delta interval.
	DefaultProjectionQuiet = 5 * time.Second
	// ActiveProjectionQuiet applies while this Runner manages a running Agent for
	// the lease: someone is reading that conversation, so waiting any quiet
	// period shows every reply later than the file it came from. Zero means the
	// change is due on the next observation; one pass still coalesces the writes
	// that land between two observations into one envelope.
	ActiveProjectionQuiet = time.Duration(0)
	// ActiveProjectionMaxWait still sends while an Agent keeps writing, so a busy
	// turn cannot starve its own projection.
	ActiveProjectionMaxWait = 3 * time.Second
)

// ProjectionDebounce is the debounce policy for one lease. A managed Agent sends
// on the next observation; an observation-only lease keeps the calmer default so
// background sessions do not spend budget just because a page is open.
func ProjectionDebounce(active bool) Debounce {
	if active {
		return Debounce{Quiet: ActiveProjectionQuiet, MaxWait: ActiveProjectionMaxWait}
	}
	return NewDebounce(DefaultProjectionQuiet)
}

// Debounce decides when a changed source is due.
type Debounce struct {
	Quiet   time.Duration
	MaxWait time.Duration
}

// NewDebounce returns the default policy for a quiet period. A zero or negative
// value selects DefaultDeltaInterval.
func NewDebounce(quiet time.Duration) Debounce {
	if quiet <= 0 {
		quiet = DefaultDeltaInterval
	}
	return Debounce{Quiet: quiet, MaxWait: 5 * quiet}
}

// Due reports whether work should run now. changedAt is the last time a change
// was observed; zero means the source is clean. dirtySince is the first change
// observed since the last successful commit. Due when the source has been quiet
// for Quiet, or when unsent changes have waited MaxWait. The second rule stops a
// source that never settles from starving forever.
func (d Debounce) Due(now, changedAt, dirtySince time.Time) bool {
	if changedAt.IsZero() {
		return false
	}
	if now.Sub(changedAt) >= d.Quiet {
		return true
	}
	return !dirtySince.IsZero() && now.Sub(dirtySince) >= d.MaxWait
}
