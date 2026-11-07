package content

import (
	"time"
)

func SetClockForTest(b *Blobs, now func() time.Time) { b.now = now }

// SetCleanupIntervalForTest shortens the managed cleanup pause. Call it before RunCleanup.
func SetCleanupIntervalForTest(b *Blobs, every time.Duration) { b.cleanupEvery = every }
