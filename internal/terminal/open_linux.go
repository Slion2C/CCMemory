//go:build linux

package terminal

import (
	"errors"
	"os"
	"time"

	"agentrepo/internal/platform/processjob"
)

// OpenHidden uses the same kernel descendant boundary as managed Runner runs.
func OpenHidden(self, specPath string) error {
	j, err := processjob.Start(self, []string{"__terminal", specPath}, append(os.Environ(), "AGENTREPO_WORKER_STDIO=1"))
	if err != nil {
		return err
	}
	go func() {
		defer j.Close()
		for {
			if n, err := j.Active(); err != nil || n == 0 {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	return nil
}

func OpenNative(self, specPath string) error {
	return errors.New("Linux 请使用网页终端；未配置桌面终端程序")
}
