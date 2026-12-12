package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/protocol/hook"
	terminal "agentrepo/internal/terminal"
	records "agentrepo/internal/terminal/internal/records"

	"github.com/aymanbagabas/go-pty"
	"golang.org/x/term"
)

// Run is the internal worker entry point: one launch spec becomes exactly one
// PTY driving exactly one Agent process. The worker normally has no console
// window; the browser terminal is its surface.
//
// It is invoked as `agentrepo __terminal <spec>` by Manager.Open. The worker
// never touches native transcripts; it only inherits the native home via the
// Agent's environment variable.
func Run(specPath string) error {
	if runtime.GOOS == "linux" && (os.Getpid() != 1 || os.Getenv("AGENTREPO_PID_NAMESPACE") != "1") {
		return fmt.Errorf("Linux Worker 必须由独立 PID namespace 的监督者启动")
	}
	return runWorker(context.Background(), specPath, workerIO)
}

// runWithIO is the same worker with explicit console streams. It is unexported
// because it exists only for in-package tests: production always attaches the
// native console above. Ticket #9 attaches the browser bridge inside runAgent
// without changing the entry point.
func runWithIO(specPath string, in io.Reader, out io.Writer) error {
	return runWithIOContext(context.Background(), specPath, in, out)
}

// runWithIOContext is runWithIO with cancellation. Cancelling ctx stops the
// worker's own Agent child and PTY, then returns once the lock and endpoint are
// released. Production never cancels: Run passes context.Background().
func runWithIOContext(ctx context.Context, specPath string, in io.Reader, out io.Writer) error {
	return runWorker(ctx, specPath, func() (io.Reader, io.Writer, func(), error) {
		return in, out, func() {}, nil
	})
}

// runWorker owns the launch lifecycle shared by both entry points: read the
// spec, claim the session lock, report opening, run the Agent, then release the
// lock and the console handles.
func runWorker(ctx context.Context, specPath string, streams func() (io.Reader, io.Writer, func(), error)) (err error) {
	spec, err := readSpec(specPath)
	if err != nil {
		return err
	}
	log := newLaunchLog(specPath, spec)
	defer log.Close()
	// The final error must also reach the log file: a hidden worker has no
	// console, so its stderr is the null device. This runs before Close because
	// defers unwind last-in-first-out.
	defer func() {
		if err != nil {
			log.printf("Worker 退出：错误：%v", err)
		}
	}()
	// The worker pid is recorded for hidden launches: with no console window the
	// log is the only place an operator or a test can find the process again.
	log.printf("Worker 启动：pid=%d id=%s agent=%s cwd=%s home=%s", os.Getpid(), spec.ID, spec.Agent, spec.CWD, spec.Home)
	report := newReporter(spec, specPath, log)
	// Ticket #12: the worker owns the per-session lock for its whole lifetime.
	// The service only reserves the key with O_EXCL and probes this lock; it
	// never holds or releases a live worker's lock. Refusing here is the last
	// line of defence against a second PTY for one native session.
	lock, err := records.HoldSessionLock(spec.SessionLockKey(), specPath)
	if err != nil {
		report.set(terminal.StatusFailed, err.Error())
		return err
	}
	defer records.ReleaseSessionLock(lock)
	// Local mode and a Hub Runner keep separate data directories but share the
	// native home. The shared fence is what stops the other instance from
	// driving the same conversation; it is held for the Agent's whole lifetime.
	sharedLock, sharedErr := terminal.HoldSharedLock(spec.SharedLockDir, spec.SessionLockKey(), terminal.SharedOwner{
		Mode: spec.OwnerMode, Agent: spec.Agent, SessionID: spec.SessionID,
		CWD: spec.CWD, Home: spec.Home, LaunchID: spec.ID, PID: os.Getpid(), Created: spec.Created,
	})
	if sharedErr != nil {
		report.set(terminal.StatusFailed, sharedErr.Error())
		return sharedErr
	}
	defer terminal.ReleaseSharedLock(sharedLock, spec.SharedLockDir, spec.SessionLockKey())
	report.set(terminal.StatusOpening, "")

	in, out, cleanup, err := streams()
	if err != nil {
		report.set(terminal.StatusFailed, fmt.Sprintf("无法连接原生终端窗口：%v", err))
		return err
	}
	runErr := runSpec(ctx, spec, specPath, report, in, out, log)
	// Release the session lock before console teardown. The Agent has exited and
	// the reported state is already terminal, so a new open must not see a
	// stale "still running" verdict while the console handles are closed. The
	// deferred release below stays as a guard for the early-error paths.
	records.ReleaseSessionLock(lock)
	terminal.ReleaseSharedLock(sharedLock, spec.SharedLockDir, spec.SessionLockKey())
	log.printf("Worker 收尾：会话锁已释放")
	cleanup()
	log.printf("Worker 收尾完成")
	return runErr
}

// workerIO wires the worker to its console when one exists. AGENTREPO_WORKER_STDIO=1
// is the default hidden mode (and the Playwright seam): the worker uses piped
// standard streams instead of a desktop console. Production hidden launches get
// the null device, so every diagnostic goes to <data-dir>/logs/<id>.log.
func workerIO() (io.Reader, io.Writer, func(), error) {
	if os.Getenv("AGENTREPO_WORKER_STDIO") == "1" {
		return os.Stdin, os.Stdout, func() {}, nil
	}
	return openConsole()
}

func readSpec(path string) (terminal.Spec, error) {
	spec, err := records.Read[terminal.Spec](path)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return terminal.Spec{}, fmt.Errorf("无法读取终端启动登记：%w", err)
		}
		return terminal.Spec{}, fmt.Errorf("终端启动登记已损坏：%w", err)
	}
	return spec, nil
}

// reporter writes the worker-owned <id>.state file. Every transition is
// replaced atomically so the service never observes a half-written state.
type reporter struct {
	mu    sync.Mutex
	path  string
	log   *launchLog
	state terminal.State
}

func newReporter(spec terminal.Spec, specPath string, log *launchLog) *reporter {
	return &reporter{
		path: records.StatePathFor(specPath),
		log:  log,
		state: terminal.State{
			ID:      spec.ID,
			Key:     spec.Key,
			Agent:   spec.Agent,
			CWD:     spec.CWD,
			Status:  terminal.StatusOpening,
			Created: spec.Created,
		},
	}
}

// applyHook records one Agent-reported event on the launch state. It runs on
// the worker's channel goroutine, so it takes the same mutex as set and lets
// the service read a single consistent state file.
func (r *reporter) applyHook(payload hook.Payload) {
	activity := payload.Activity()
	if payload.SessionID == "" && payload.TranscriptPath == "" && activity == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state.Status != terminal.StatusRunning && r.state.Status != terminal.StatusOpening {
		// A hook that arrives after the Agent exited must not reopen the launch
		// as active; the exit evidence wins. Opening is allowed because a fast
		// SessionStart can beat the running report.
		return
	}
	if payload.SessionID != "" {
		r.state.NativeSessionID = payload.SessionID
	}
	if payload.TranscriptPath != "" {
		r.state.TranscriptPath = payload.TranscriptPath
	}
	if activity != "" {
		r.state.Activity = activity
		r.state.ActivityUpdatedAt = time.Now().UTC()
	}
	_ = records.Write(r.path, r.state)
}

func (r *reporter) set(status, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.Status = status
	r.state.Error = message
	r.state.Updated = time.Now().UTC()
	if r.log != nil {
		if message == "" {
			r.log.printf("状态：%s", status)
		} else {
			r.log.printf("状态：%s；错误：%s", status, message)
		}
	}
	_ = records.Write(r.path, r.state)
}

// runSpec owns the status transitions around one Agent run. Errors before the
// Agent starts are launch failures; errors after it starts mean the native
// process exited and are reported as exited with a diagnostic.
func runSpec(ctx context.Context, spec terminal.Spec, specPath string, report *reporter, in io.Reader, out io.Writer, log *launchLog) error {
	started, err := runAgent(ctx, spec, specPath, in, out, report, log)
	if err != nil {
		if started {
			report.set(terminal.StatusExited, err.Error())
		} else {
			report.set(terminal.StatusFailed, err.Error())
		}
		return err
	}
	report.set(terminal.StatusExited, "")
	return nil
}

// runAgent is the single PTY / single process seam. The browser bridge fans the
// same PTY output out to the service while the native console keeps working;
// neither side owns the process lifecycle. Before any Agent process exists it
// joins this worker to a kill-on-close Job Object (Windows), and refuses the
// launch if that supervision cannot be established (ticket #13).
func runAgent(ctx context.Context, spec terminal.Spec, specPath string, in io.Reader, out io.Writer, report *reporter, log *launchLog) (started bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cmd, err := Command(spec)
	if err != nil {
		return false, err
	}
	// Logged before supervision so a launch refused by the Job Object still
	// shows which command would have run; the hook line below records the
	// process-scoped additions once the channel exists.
	log.printf("Agent 命令：%s %s；工作目录：%s", cmd.Path, strings.Join(cmd.Args[1:], " "), cmd.Dir)

	// Ticket #13: the worker must be inside a KILL_ON_JOB_CLOSE Job Object
	// before the PTY and Agent exist. Without it a worker crash would leave the
	// Agent (and its children) running as orphans, so the launch fails closed
	// with a readable reason instead of starting an unmanaged process tree.
	if err := protectWorker(); err != nil {
		readable := fmt.Errorf("无法建立 Job Object 进程树监督，已拒绝启动 Agent：%w", err)
		log.printf("Job Object 监督建立失败：%v", err)
		return false, readable
	}
	if runtime.GOOS == "linux" {
		log.printf("PID namespace 监督就绪：Worker 为 namespace init，退出后内核清理全部后代")
	} else {
		log.printf("Job Object 监督就绪：Worker 已加入启用 KILL_ON_JOB_CLOSE 的进程树")
	}

	terminalPTY, err := pty.New()
	if err != nil {
		return false, fmt.Errorf("无法创建 PTY：%w", err)
	}
	var closeOnce sync.Once
	closePTY := func() { closeOnce.Do(func() { _ = terminalPTY.Close() }) }
	defer closePTY()

	cols, rows := consoleSize(out)
	if err := terminalPTY.Resize(cols, rows); err != nil {
		return false, fmt.Errorf("无法设置终端尺寸：%w", err)
	}

	// The worker owns the loopback channel. The endpoint file only exists while
	// this worker is alive, so the service can tell "not ready" from "running".
	bridge := newBridge(terminalPTY, cols, rows, spec.Writable)
	channel, endpoint, hookToken, err := listenWorkerChannel(bridge, specPath, report.applyHook)
	if err != nil {
		return false, err
	}
	defer channel.Close()
	defer bridge.Close()

	// Launch-scoped hook injection happens after the channel exists because the
	// Agent must be told where to report. Only the least-privilege hook token is
	// injected; the control token stays in the endpoint metadata. Claude takes
	// the whole configuration as a command-line JSON string, so nothing global
	// is edited.
	hookArgs, hookEnv := hookInjection(
		spec.CLI,
		endpoint.Address,
		hookToken,
		readPathNote(spec.Home),
	)
	cmd.Args = append(cmd.Args, hookArgs...)
	cmd.Env = append(cmd.Env, hookEnv...)
	if len(hookArgs) > 0 {
		log.printf("Hook 注入：进程级 --settings 已附加（%d 个环境变量）", len(hookEnv))
	}

	agent := terminalPTY.Command(cmd.Path, cmd.Args[1:]...)
	agent.Dir = cmd.Dir
	agent.Env = append(append([]string{}, cmd.Env...), "TERM=xterm-256color")
	if err := agent.Start(); err != nil {
		log.printf("Agent 启动失败：%v", err)
		return false, fmt.Errorf("无法启动 Agent 进程：%w", err)
	}
	if agent.Process != nil {
		log.printf("Agent 已启动：pid=%d", agent.Process.Pid)
	}
	// Cancellation stops only this worker's direct Agent child and its PTY. The
	// Job Object (or PID namespace on Linux) reaps any grandchildren. Production
	// never cancels, so this watcher only ends on stopWatch.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			log.printf("Worker 收到取消：结束 Agent 进程")
			if agent.Process != nil {
				_ = agent.Process.Kill()
			}
			closePTY()
		case <-stopWatch:
		}
	}()
	report.set(terminal.StatusRunning, "")

	// Console input and (when explicitly enabled) browser input both write
	// through the bridge's one input lock.
	go func() {
		buf := make([]byte, 4096)
		for {
			n, readErr := in.Read(buf)
			if n > 0 {
				_, _ = bridge.WriteInput(buf[:n])
			}
			if readErr != nil {
				return
			}
		}
	}()

	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		buf := make([]byte, 32<<10)
		for {
			n, readErr := terminalPTY.Read(buf)
			if n > 0 {
				// Browser fan-out first: a slow browser must never delay the
				// native console (and it is dropped, not blocked, by the bridge).
				_, _ = bridge.Write(buf[:n])
				_, _ = out.Write(buf[:n])
			}
			if readErr != nil {
				return
			}
		}
	}()

	waitErr := agent.Wait()
	closePTY()
	select {
	case <-outputDone:
	case <-time.After(time.Second):
	}
	exitCode := -1
	if agent.ProcessState != nil {
		exitCode = agent.ProcessState.ExitCode()
	}
	if waitErr != nil {
		log.printf("Agent 已退出：exit code=%d；错误：%v", exitCode, waitErr)
		return true, fmt.Errorf("Agent 进程退出：%w", waitErr)
	}
	log.printf("Agent 已退出：exit code=%d", exitCode)
	return true, nil
}

// consoleSize reads the native console size; tests and headless workers fall
// back to a conventional terminal size.
func consoleSize(out io.Writer) (int, int) {
	if file, ok := out.(*os.File); ok {
		if cols, rows, err := term.GetSize(int(file.Fd())); err == nil && cols > 0 && rows > 0 {
			return cols, rows
		}
	}
	return 100, 30
}
