package terminal

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aymanbagabas/go-pty"
	"golang.org/x/term"
)

// Run is the internal worker entry point: one launch spec becomes exactly one
// PTY driving exactly one Agent process in this process's native console.
//
// It is invoked as `agentrepo __terminal <spec>` by Manager.Open. The worker
// never touches native transcripts; it only inherits the native home via the
// Agent's environment variable.
func Run(specPath string) error {
	spec, err := readSpec(specPath)
	if err != nil {
		return err
	}
	log := newLaunchLog(specPath, spec)
	defer log.Close()
	log.printf("Worker 启动：id=%s agent=%s cwd=%s home=%s", spec.ID, spec.Agent, spec.CWD, spec.Home)
	report := newReporter(spec, specPath, log)
	// Ticket #12: the worker owns the per-session lock for its whole lifetime.
	// The service only reserves the key with O_EXCL and probes this lock; it
	// never holds or releases a live worker's lock. Refusing here is the last
	// line of defence against a second PTY for one native session.
	lock, err := holdSessionLock(spec, specPath)
	if err != nil {
		report.set(StatusFailed, err.Error())
		return err
	}
	defer releaseSessionLock(lock)
	report.set(StatusOpening, "")

	in, out, cleanup, err := workerIO()
	if err != nil {
		report.set(StatusFailed, fmt.Sprintf("无法连接原生终端窗口：%v", err))
		return err
	}
	runErr := runSpec(spec, specPath, report, in, out, log)
	// Release the session lock before console teardown. The Agent has exited and
	// the reported state is already terminal, so a new open must not see a
	// stale "still running" verdict while the console handles are closed. The
	// deferred release below stays as a guard for the early-error paths.
	releaseSessionLock(lock)
	log.printf("Worker 收尾：会话锁已释放")
	cleanup()
	log.printf("Worker 收尾完成")
	return runErr
}

// workerIO wires the worker to its native console. AGENTREPO_WORKER_STDIO=1 is
// the headless seam used by Playwright: the test process starts the worker with
// piped standard streams instead of a desktop console, exactly like the
// non-Windows fallback. Production never sets it.
func workerIO() (io.Reader, io.Writer, func(), error) {
	if os.Getenv("AGENTREPO_WORKER_STDIO") == "1" {
		return os.Stdin, os.Stdout, func() {}, nil
	}
	return openConsole()
}

// RunWithIO runs one spec against explicit console streams. Run wires the real
// native console; tests and future embedding use this seam. Ticket #9 attaches
// the browser bridge inside runAgent without changing the entry point.
func RunWithIO(specPath string, in io.Reader, out io.Writer) error {
	spec, err := readSpec(specPath)
	if err != nil {
		return err
	}
	log := newLaunchLog(specPath, spec)
	defer log.Close()
	log.printf("Worker 启动：id=%s agent=%s cwd=%s home=%s", spec.ID, spec.Agent, spec.CWD, spec.Home)
	report := newReporter(spec, specPath, log)
	lock, err := holdSessionLock(spec, specPath)
	if err != nil {
		report.set(StatusFailed, err.Error())
		return err
	}
	defer releaseSessionLock(lock)
	report.set(StatusOpening, "")
	return runSpec(spec, specPath, report, in, out, log)
}

func readSpec(path string) (Spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Spec{}, fmt.Errorf("无法读取终端启动登记：%w", err)
	}
	var spec Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return Spec{}, fmt.Errorf("终端启动登记已损坏：%w", err)
	}
	return spec, nil
}

// reporter writes the worker-owned <id>.state file. Every transition is
// replaced atomically so the service never observes a half-written state.
type reporter struct {
	mu    sync.Mutex
	path  string
	log   *launchLog
	state State
}

func newReporter(spec Spec, specPath string, log *launchLog) *reporter {
	return &reporter{
		path: statePathFor(specPath),
		log:  log,
		state: State{
			ID:      spec.ID,
			Key:     spec.Key,
			Agent:   spec.Agent,
			CWD:     spec.CWD,
			Status:  StatusOpening,
			Created: spec.Created,
		},
	}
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
	data, err := json.Marshal(r.state)
	if err != nil {
		return
	}
	_ = writeAtomic(r.path, data)
}

// writeAtomic replaces a small status file, retrying the rename on Windows
// sharing violations caused by a concurrent reader.
func writeAtomic(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	name := file.Name()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		if renameErr = os.Rename(name, path); renameErr == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = os.Remove(name)
	return renameErr
}

// runSpec owns the status transitions around one Agent run. Errors before the
// Agent starts are launch failures; errors after it starts mean the native
// process exited and are reported as exited with a diagnostic.
func runSpec(spec Spec, specPath string, report *reporter, in io.Reader, out io.Writer, log *launchLog) error {
	started, err := runAgent(spec, specPath, in, out, func() { report.set(StatusRunning, "") }, log)
	if err != nil {
		if started {
			report.set(StatusExited, err.Error())
		} else {
			report.set(StatusFailed, err.Error())
		}
		return err
	}
	report.set(StatusExited, "")
	return nil
}

// runAgent is the single PTY / single process seam. The browser bridge fans the
// same PTY output out to the service while the native console keeps working;
// neither side owns the process lifecycle. Before any Agent process exists it
// joins this worker to a kill-on-close Job Object (Windows), and refuses the
// launch if that supervision cannot be established (ticket #13).
func runAgent(spec Spec, specPath string, in io.Reader, out io.Writer, onRunning func(), log *launchLog) (started bool, err error) {
	cmd, err := Command(spec)
	if err != nil {
		return false, err
	}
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
	log.printf("Job Object 监督就绪：Worker 已加入启用 KILL_ON_JOB_CLOSE 的进程树")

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
	channel, err := listenWorkerChannel(bridge, specPath)
	if err != nil {
		return false, err
	}
	defer channel.Close()
	defer bridge.Close()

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
	onRunning()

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
