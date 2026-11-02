package datalock

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

// AcquireDataLock claims <dir>/server.lock. Callers that write the hub
// database must hold this lock before opening SQLite. Pass the lock to
// NewAdopted, or Unlock and Close it. A second process receives the same
// busy error as New.
func Acquire(dir string) (*flock.Flock, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建数据目录：%w", err)
	}
	dataLock := flock.New(filepath.Join(dir, "server.lock"))
	held, err := dataLock.TryLock()
	if err != nil {
		_ = dataLock.Close()
		return nil, fmt.Errorf("无法锁定数据目录 %s：%w", dir, err)
	}
	if !held {
		_ = dataLock.Close()
		return nil, fmt.Errorf("数据目录 %s 已被另一个 AgentRepo 服务占用；同一数据目录同时只能运行一个服务，请先退出那个实例或改用不同的 --data-dir", dir)
	}
	return dataLock, nil
}
