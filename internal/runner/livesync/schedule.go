package livesync

import "time"

const (
	// DefaultDeltaInterval is the quiet period before a changed source is uploaded as a delta.
	DefaultDeltaInterval = 60 * time.Second
	// DefaultProjectionQuiet is the calmer policy available for tests and for
	// callers that want batching. Production projection does not use it: a reader
	// waiting on a conversation should not wait for the file to settle.
	DefaultProjectionQuiet = 5 * time.Second
	// ProjectionMaxWait still sends while an Agent keeps writing, so a busy turn
	// can never starve its own projection.
	ProjectionMaxWait = 3 * time.Second
)

// ProjectionPolicy is the single projection policy for this Runner: a changed
// source is due on the next observation, and one pass still coalesces whatever
// landed between two observations into one envelope. `--delta-interval` governs
// canonical history and native deltas, not this stream.
func ProjectionPolicy() Debounce {
	return Debounce{Quiet: 0, MaxWait: ProjectionMaxWait}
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
