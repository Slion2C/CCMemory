// Package atomicfile replaces small metadata files with one durable,
// crash-safe write policy shared by the session metadata store, the terminal
// launch registry and the worker state files.
package atomicfile

import (
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Write replaces path with data: the bytes go to a temporary file in the same
// directory, are flushed to disk, and the temporary file is renamed over the
// destination. A reader therefore sees either the old or the new content, never
// a half-written document.
//
// The rename retries briefly. On Windows a concurrent reader (search indexer,
// antivirus, editor, another request) can hold the destination open for a few
// milliseconds and turn the replace into a sharing violation; that is the
// production failure this policy exists for. There used to be two helpers with
// divergent attempts and delays for exactly the same job; every caller now gets
// this one policy.
func Write(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := file.Name()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return Replace(name, path)
}

// Replace renames a fully written temporary file over dest with the retry
// policy Write uses. Callers that stream their payload (rather than holding it
// in memory) can write a temp file beside the destination, fsync it, and reuse
// this. The temp file must be on the same filesystem as dest.
func Replace(temp, dest string) error {
	attempts := 3
	if runtime.GOOS == "windows" {
		attempts = 20
	}
	var renameErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if renameErr = os.Rename(temp, dest); renameErr == nil {
			return nil
		}
		if attempt+1 < attempts {
			time.Sleep(time.Duration(10*(attempt+1)) * time.Millisecond)
		}
	}
	_ = os.Remove(temp)
	return renameErr
}
