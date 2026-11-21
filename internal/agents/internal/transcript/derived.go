package transcript

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/safefs"
)

// MaxDerivedBytes bounds how large an existing derived JSONL log may grow
// before WriteDerived refuses to read it whole.
const MaxDerivedBytes int64 = 256 << 20

// WriteDerived keeps an append-only derived JSONL log at path synchronized with
// lines. Each element of lines must be a single record without a trailing
// newline. When the existing file is an exact byte prefix of the target content,
// only the new suffix is appended in place so file identity stays unchanged.
// When the contents match, it is a no-op. Otherwise a temporary file in the
// same directory is atomically renamed over path and rewritten is true.
func WriteDerived(path string, lines [][]byte) (rewritten bool, err error) {
	if path == "" {
		return false, errors.New("derived transcript path is empty")
	}
	cleanPath, err := safefs.PlainAbsolutePath(path, true)
	if err != nil {
		return false, err
	}

	total := 0
	for _, line := range lines {
		total += len(line) + 1
	}
	if int64(total) > MaxDerivedBytes {
		return false, safefs.ErrObjectTooLarge
	}
	desired := make([]byte, 0, total)
	for _, line := range lines {
		desired = append(desired, line...)
		desired = append(desired, '\n')
	}

	if err := os.MkdirAll(filepath.Dir(cleanPath), 0o700); err != nil {
		return false, err
	}

	st, err := os.Lstat(cleanPath)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if err == nil {
		if !st.Mode().IsRegular() {
			return false, fmt.Errorf("%w: %s", safefs.ErrNotRegular, cleanPath)
		}
		if st.Size() > MaxDerivedBytes {
			return false, safefs.ErrObjectTooLarge
		}
		existing, err := safefs.ReadBounded(context.Background(), cleanPath, MaxDerivedBytes)
		if err != nil {
			return false, err
		}
		if bytes.Equal(existing, desired) {
			return false, nil
		}
		if len(existing) < len(desired) && bytes.Equal(existing, desired[:len(existing)]) {
			f, err := os.OpenFile(cleanPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return false, err
			}
			opened, statErr := f.Stat()
			if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(st, opened) {
				_ = f.Close()
				if statErr != nil {
					return false, statErr
				}
				return false, safefs.ErrSourceChanged
			}
			if _, err := f.Write(desired[len(existing):]); err != nil {
				_ = f.Close()
				return false, err
			}
			if err := f.Sync(); err != nil {
				_ = f.Close()
				return false, err
			}
			if err := f.Close(); err != nil {
				return false, err
			}
			return false, nil
		}
	}

	if err := atomicfile.Write(cleanPath, desired); err != nil {
		return false, err
	}
	return true, nil
}
