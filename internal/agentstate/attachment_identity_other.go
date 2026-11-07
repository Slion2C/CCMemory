//go:build !windows

package agentstate

import (
	"os"
	"syscall"
)

// fileLinkCount reports the POSIX hard-link count for an open file. A value
// above one means the same bytes are reachable through another name.
func fileLinkCount(file *os.File) (uint64, error) {
	var stat syscall.Stat_t
	if err := syscall.Fstat(int(file.Fd()), &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Nlink), nil
}
