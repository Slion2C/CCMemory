package sqlite

import (
	"time"
)

// stampLayout is fixed-width so SQLite text comparison matches time order.
// RFC3339Nano drops trailing zeros and must not be used for expiry checks.
const stampLayout = "2006-01-02T15:04:05.000000000Z"

func stamp(t time.Time) string {
	return t.UTC().Format(stampLayout)
}

func parseStamp(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if parsed, err := time.Parse(stampLayout, raw); err == nil {
		return parsed, nil
	}
	return time.Parse(time.RFC3339Nano, raw)
}
