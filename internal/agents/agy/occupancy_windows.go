//go:build windows

package agy

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

const errLockViolation syscall.Errno = 33

// probeWriterLock takes a non-blocking exclusive byte-range lock on path.
// On Windows, agy holds presence/<uuid>.lock with LockFileEx while allowing
// shared opens, so CreateFile(share=0) does not detect it (ADR-0008 §4).
func probeWriterLock(path string) (bool, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	handle, err := windows.CreateFile(
		p,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, errLockViolation) {
			return true, nil
		}
		return false, err
	}
	defer windows.CloseHandle(handle)

	var ov windows.Overlapped
	err = windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov)
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, errLockViolation) {
			return true, nil
		}
		return false, err
	}
	_ = windows.UnlockFileEx(handle, 0, 1, 0, &ov)
	return false, nil
}
