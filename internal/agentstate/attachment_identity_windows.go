//go:build windows

package agentstate

import (
	"os"
	"syscall"
)

// fileLinkCount reports the Windows hard-link count for an open file. A value
// above one means the same bytes are reachable through another name.
func fileLinkCount(file *os.File) (uint64, error) {
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &info); err != nil {
		return 0, err
	}
	return uint64(info.NumberOfLinks), nil
}
