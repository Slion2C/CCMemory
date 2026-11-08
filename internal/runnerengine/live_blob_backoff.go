package runnerengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/platform/atomicfile"
)

// Throttle backoff for scheduled stepped blob uploads.
//
// A 429 from the Hub refuses one request and stores nothing. The cursor and every
// stored part stay as they were. This file keeps a small local record beside the
// cursor, which says when that cursor may send its next request. The record is read
// before any local seal hash or network request, so a waiting upload reserves no
// quota and sends no HTTP. The record is local only and is never sent to the Hub.

const (
	liveBlobRetryVersion = 1
	// liveBlobBackoffBase is the first wait after a refusal, when the Hub's own
	// Retry-After is shorter. Each further consecutive refusal doubles the wait.
	liveBlobBackoffBase = time.Minute
	liveBlobBackoffMax  = time.Hour
)

// liveBlobRetry is the persisted state of one throttled cursor. Digest binds the
// record to the object, so a record for another object is rejected.
type liveBlobRetry struct {
	Version   int       `json:"version"`
	Digest    string    `json:"digest"`
	NotBefore time.Time `json:"notBefore"`
	Attempts  int       `json:"attempts"`
}

// errLiveBlobRetryInvalid means the retry record exists but cannot be trusted. The
// caller sends nothing and leaves the file in place.
var errLiveBlobRetryInvalid = errors.New("上传限流记录无效，已停止该对象的上传")

// liveBlobBackoff returns how long to wait after the attempts-th consecutive
// refusal. The Hub's Retry-After is a floor, so the wait is never shorter than
// it. The wait doubles from liveBlobBackoffBase and never exceeds liveBlobBackoffMax.
func liveBlobBackoff(attempts int, serverWait time.Duration) time.Duration {
	delay := liveBlobBackoffBase
	for i := 1; i < attempts && delay < liveBlobBackoffMax; i++ {
		delay *= 2
	}
	return min(max(delay, serverWait), liveBlobBackoffMax)
}

// liveBlobRetryPath names the record beside the cursor, which shares the same
// stable key over lineage, copy, project, session, kind and digest.
func liveBlobRetryPath(cursorPath string) string {
	return strings.TrimSuffix(cursorPath, ".json") + ".retry.json"
}

// loadLiveBlobRetry returns the record for digest, or ok=false when none exists.
// A record that cannot be parsed, has another version, or names another digest
// fails closed with errLiveBlobRetryInvalid.
func loadLiveBlobRetry(path, digest string) (liveBlobRetry, bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return liveBlobRetry{}, false, nil
	}
	if err != nil {
		return liveBlobRetry{}, false, err
	}
	var rec liveBlobRetry
	if err := json.Unmarshal(raw, &rec); err != nil {
		return liveBlobRetry{}, false, fmt.Errorf("%w：%v", errLiveBlobRetryInvalid, err)
	}
	if rec.Version != liveBlobRetryVersion || rec.Digest != digest || rec.NotBefore.IsZero() || rec.Attempts < 1 {
		return liveBlobRetry{}, false, errLiveBlobRetryInvalid
	}
	return rec, true, nil
}

// saveLiveBlobRetry writes the record atomically. Callers reach it only after
// loadLiveBlobRetry succeeded for this path, so an unreadable record is never
// overwritten.
func saveLiveBlobRetry(path string, rec liveBlobRetry) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(path, raw)
}

// clearLiveBlobRetry removes the record after a request succeeded. A missing record
// is not an error. The cursor and the publish request are left alone.
func clearLiveBlobRetry(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// now is the store's clock, set from the worker. Tests replace it through the
// worker's clock, and the default is the wall clock.
func (b *LiveBlobStore) now() time.Time {
	if b.clock != nil {
		return b.clock()
	}
	return time.Now()
}
