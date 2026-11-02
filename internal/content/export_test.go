package content

import (
	"time"
)

func SetClockForTest(b *Blobs, now func() time.Time) { b.now = now }
