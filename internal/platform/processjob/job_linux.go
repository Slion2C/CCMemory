//go:build linux

package processjob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Job owns a dedicated user/PID namespace. Its root is namespace init; Linux
// kills all remaining namespace members when init dies (including setsid and
// double-fork descendants). Wait completes after this kernel teardown. A live
// boundary counts as one; only a reaped init can report zero.
type Job struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	done   chan struct{}
	closed bool
}

func Start(executable string, args, env []string) (*Job, error) {
	cmd := exec.Command(executable, args...)
	cmd.Env = append(append([]string{}, env...), "AGENTREPO_PID_NAMESPACE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
		Pdeathsig:                  syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		return nil, &NotCreatedError{Err: fmt.Errorf("无法建立 Linux user/PID namespace 进程树监督（检查 user namespace 与容器 seccomp 权限）：%w", err)}
	}
	j := &Job{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(j.done) }()
	return j, nil
}

func (j *Job) Active() (uint32, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return 0, errors.New("监督句柄已关闭，停止状态未知")
	}
	select {
	case <-j.done:
		return 0, nil
	default:
		return 1, nil
	}
}

// IdlePair requires the live namespace init worker and its single child Agent.
func (j *Job) IdlePair() bool {
	if n, err := j.Active(); err != nil || n != 1 {
		return false
	}
	children, err := processChildren(strconv.Itoa(j.cmd.Process.Pid))
	if err != nil || len(children) != 1 {
		return false
	}
	other, err := processChildren(children[0])
	if err != nil || len(other) != 0 {
		return false
	}
	n, err := j.Active()
	return err == nil && n == 1
}
func processChildren(pid string) ([]string, error) {
	tasks, err := os.ReadDir(filepath.Join("/proc", pid, "task"))
	if err != nil {
		return nil, err
	}
	var children []string
	for _, task := range tasks {
		data, err := os.ReadFile(filepath.Join("/proc", pid, "task", task.Name(), "children"))
		if err != nil {
			return nil, err
		}
		children = append(children, strings.Fields(string(data))...)
	}
	return children, nil
}

func (j *Job) Stop(ctx context.Context) error {
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return errors.New("监督句柄已关闭，停止状态未知")
	}
	// os.Process retains a pidfd on supported kernels; never signal by a
	// remembered numeric pid that could have been reused.
	err := j.cmd.Process.Kill()
	j.mu.Unlock()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	select {
	case <-j.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (j *Job) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return nil
	}
	j.mu.Unlock()
	if err := j.Stop(ctx); err != nil {
		return err
	}
	j.mu.Lock()
	j.closed = true
	j.mu.Unlock()
	return nil
}
