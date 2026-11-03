//go:build windows

// Package processjob owns an OS-enforced descendant boundary. The worker is
// created suspended, assigned before it can create children, then resumed.
package processjob

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type Job struct {
	mu     sync.Mutex
	handle windows.Handle
	root   windows.Handle
}

func Start(executable string, args, env []string) (*Job, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	j := &Job{handle: job}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		j.Close()
		return nil, err
	}
	app, err := windows.UTF16PtrFromString(executable)
	if err != nil {
		j.Close()
		return nil, err
	}
	line, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{executable}, args...)))
	if err != nil {
		j.Close()
		return nil, err
	}
	environment := utf16.Encode([]rune(strings.Join(env, "\x00") + "\x00\x00"))
	si := windows.StartupInfo{}
	si.Cb = uint32(unsafe.Sizeof(si))
	pi := windows.ProcessInformation{}
	err = windows.CreateProcess(app, line, nil, nil, false, windows.CREATE_SUSPENDED|windows.CREATE_NO_WINDOW|windows.CREATE_UNICODE_ENVIRONMENT, &environment[0], nil, &si, &pi)
	if err != nil {
		j.Close()
		return nil, err
	}
	defer windows.CloseHandle(pi.Thread)
	j.root = pi.Process
	if err = windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		windows.TerminateProcess(pi.Process, 1)
		j.Close()
		return nil, err
	}
	if _, err = windows.ResumeThread(pi.Thread); err != nil {
		j.Close()
		return nil, err
	}
	return j, nil
}

// Active counts the whole job, including descendants left by an exited root.
func (j *Job) Active() (uint32, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return 0, errors.New("作业句柄已丢失，停止状态未知")
	}
	var info struct {
		TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
		TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
	}
	err := windows.QueryInformationJobObject(j.handle, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	return info.ActiveProcesses, err
}

func (j *Job) Stop(ctx context.Context) error {
	j.mu.Lock()
	if j.handle == 0 {
		j.mu.Unlock()
		return errors.New("作业句柄已丢失，停止状态未知")
	}
	err := windows.TerminateJobObject(j.handle, 1)
	j.mu.Unlock()
	if err != nil {
		return err
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		j.mu.Lock()
		wait, waitErr := windows.WaitForSingleObject(j.root, 0)
		j.mu.Unlock()
		if waitErr != nil {
			return waitErr
		}
		n, err := j.Active()
		if err != nil {
			return err
		}
		if n == 0 && wait == windows.WAIT_OBJECT_0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (j *Job) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return nil
	}
	err := windows.CloseHandle(j.handle)
	if j.root != 0 {
		windows.CloseHandle(j.root)
		j.root = 0
	}
	j.handle = 0
	return err
}
