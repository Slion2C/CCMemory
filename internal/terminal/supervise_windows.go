//go:build windows

package terminal

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// workerJob is the worker's Job Object handle. It is deliberately kept for the
// whole worker lifetime and never closed.
//
// KILL_ON_JOB_CLOSE only fires when the LAST handle to the job closes. Because
// the handle is non-inheritable (CreateJobObject without inheritance) and the
// worker itself is the only holder, the worker's death — clean exit, crash,
// console window closed, or TerminateProcess — closes that handle and Windows
// terminates every process still in the job: the Agent and all of its
// descendants. Closing the handle earlier would kill the Agent while the
// worker is still alive; making the handle inheritable would let a surviving
// child keep the job alive and destroy the reaping guarantee.
var workerJob windows.Handle

// protectWorker joins the current worker process to a kill-on-close Job Object
// before the PTY and the Agent exist, so every descendant the worker creates
// afterwards is supervised automatically. The variable is the test seam for
// simulating a setup failure; production code never replaces it.
var protectWorker = joinKillOnCloseJob

func joinKillOnCloseJob() error {
	// Run/runWithIO drive one worker per process in production. In-process tests
	// may run several; the first job already covers every later descendant, so
	// reuse it instead of leaking one handle per run.
	if workerJob != 0 {
		return nil
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("CreateJobObject 失败：%w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("设置 KILL_ON_JOB_CLOSE 失败：%w", err)
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("把 Worker 进程加入 Job Object 失败：%w", err)
	}
	// Intentionally never closed; see workerJob above.
	workerJob = job
	return nil
}
