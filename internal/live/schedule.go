package livesync

import "time"

const (
	// DefaultDeltaInterval is the quiet period before a changed source is uploaded as a delta.
	DefaultDeltaInterval = 60 * time.Second
	// DefaultCanonicalQuiet is the quiet period before deferred canonical history
	// records are flushed to the Hub. Canonical history is what the Hub
	// conversation view renders, so it follows near real time instead of the
	// delta schedule.
	DefaultCanonicalQuiet = 5 * time.Second
	// DefaultProjectionQuiet is the quiet period before projected text is sent
	// when the opt-in projection channel is enabled.
	DefaultProjectionQuiet = 5 * time.Second
)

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
