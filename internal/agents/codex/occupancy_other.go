//go:build !windows

package codex

import (
	"errors"
	"os"
	"syscall"
)

// probeWriterLock takes a non-blocking exclusive flock. Codex holds its writer lock the
// same way, so a would-block result means another client owns the thread.
func probeWriterLock(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}
