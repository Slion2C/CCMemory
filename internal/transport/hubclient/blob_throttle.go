package hubclient

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrBlobThrottled means the Hub refused a blob request with HTTP 429. Nothing
// was stored for that request. Callers match it with errors.Is and read the
// delay from BlobThrottleError.
var ErrBlobThrottled = errors.New("服务端限流（HTTP 429），请稍后重试")

const (
	// blobRetryAfterDefault applies when the Hub sends no usable Retry-After.
	blobRetryAfterDefault = time.Minute
	blobRetryAfterMin     = time.Second
	blobRetryAfterMax     = time.Hour
)

// BlobThrottleError is returned for a 429 from the Hub. RetryAfter is the delay
// the Hub asked for, bounded to 1s..1h. A missing or unusable header gives 60s.
//
// Error is static. It never includes the response body, the request path, the
// header value or the date, so a log line cannot leak them. Compare RetryAfter
// in local diagnostics instead.
type BlobThrottleError struct {
	RetryAfter time.Duration
}

func (e *BlobThrottleError) Error() string { return ErrBlobThrottled.Error() }

// Unwrap lets errors.Is(err, ErrBlobThrottled) match a typed throttle error.
func (e *BlobThrottleError) Unwrap() error { return ErrBlobThrottled }

func blobThrottleError(res *http.Response) error {
	return &BlobThrottleError{RetryAfter: parseBlobRetryAfter(res.Header.Get("Retry-After"), time.Now())}
}

// parseBlobRetryAfter reads a Retry-After value, either delay-seconds or an HTTP
// date, and bounds it to blobRetryAfterMin..blobRetryAfterMax. now is the local
// clock used to convert a date. Negative and unparsable values give the default.
func parseBlobRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return blobRetryAfterDefault
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 {
			return blobRetryAfterDefault
		}
		return clampBlobRetryAfter(time.Duration(min(seconds, int64(blobRetryAfterMax/time.Second))) * time.Second)
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(value, "-") {
		// A number too large for int64 is still a valid, far-future delay.
		return blobRetryAfterMax
	}
	if date, err := http.ParseTime(value); err == nil {
		return clampBlobRetryAfter(date.Sub(now))
	}
	return blobRetryAfterDefault
}

func clampBlobRetryAfter(d time.Duration) time.Duration {
	return min(max(d, blobRetryAfterMin), blobRetryAfterMax)
}
