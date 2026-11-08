package content

import (
	"time"
)

func SetClockForTest(b *Blobs, now func() time.Time) { b.now = now }

// SetCleanupIntervalForTest shortens the managed cleanup pause. Call it before RunCleanup.
func SetCleanupIntervalForTest(b *Blobs, every time.Duration) { b.cleanupEvery = every }

// SetRemoveAllForTest replaces the cleanup RemoveAll for one test and returns a
// restore function. Tests that need a fault inject it here because the CAS no
// longer takes a whole Files port.
func SetRemoveAllForTest(fn func(string) error) func() {
	previous := removeAll
	removeAll = fn
	return func() { removeAll = previous }
}
