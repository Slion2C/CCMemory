//go:build windows

package codex

import (
	"errors"
	"syscall"
)

// Windows share and lock violation codes. syscall does not export them, and the values
// are stable Win32 error numbers.
const (
	errSharingViolation syscall.Errno = 32
	errLockViolation    syscall.Errno = 33
)

// probeWriterLock opens path without sharing. Codex holds its writer lock with an
// exclusive open, so a sharing violation is the signal that another client owns the
// thread. Go's os.OpenFile shares read and write, which would mask that signal.
func probeWriterLock(path string) (bool, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	handle, err := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err == nil {
		_ = syscall.CloseHandle(handle)
		return false, nil
	}
	if errors.Is(err, errSharingViolation) || errors.Is(err, errLockViolation) {
		return true, nil
	}
	return false, err
}
