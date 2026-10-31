package terminal

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	report := newReporter(spec, specPath)
	report.set(StatusOpening, "")

	in, out, cleanup, err := openConsole()
	if err != nil {
		report.set(StatusFailed, fmt.Sprintf("无法连接原生终端窗口：%v", err))
		return err
	}
	defer cleanup()
	return runSpec(spec, report, in, out)
}

// RunWithIO runs one spec against explicit console streams. Run wires the real
// native console; tests and future embedding use this seam. Ticket #9 attaches
// the browser bridge inside runSpec/runAgent without changing the entry point.
func RunWithIO(specPath string, in io.Reader, out io.Writer) error {
	spec, err := readSpec(specPath)
	if err != nil {
		return err
	}
	report := newReporter(spec, specPath)
	report.set(StatusOpening, "")
	return runSpec(spec, report, in, out)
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
	state State
}

func newReporter(spec Spec, specPath string) *reporter {
	return &reporter{
		path: statePathFor(specPath),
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
func runSpec(spec Spec, report *reporter, in io.Reader, out io.Writer) error {
	started, err := runAgent(spec, in, out, func() { report.set(StatusRunning, "") })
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

// runAgent is the single PTY / single process seam. Ticket #9 adds its bridge
// here: fan out PTY output to the browser as well as the native console, and
// accept input from it. Ticket #13 wraps the start with Job Object supervision.
func runAgent(spec Spec, in io.Reader, out io.Writer, onRunning func()) (started bool, err error) {
	cmd, err := Command(spec)
	if err != nil {
		return false, err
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

	agent := terminalPTY.Command(cmd.Path, cmd.Args[1:]...)
	agent.Dir = cmd.Dir
	agent.Env = append(append([]string{}, cmd.Env...), "TERM=xterm-256color")
	if err := agent.Start(); err != nil {
		return false, fmt.Errorf("无法启动 Agent 进程：%w", err)
	}
	onRunning()

	// Console input and (in #9) browser input both write through one lock.
	var inputMu sync.Mutex
	go func() {
		buf := make([]byte, 4096)
		for {
			n, readErr := in.Read(buf)
			if n > 0 {
				inputMu.Lock()
				_, _ = terminalPTY.Write(buf[:n])
				inputMu.Unlock()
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
	if waitErr != nil {
		return true, fmt.Errorf("Agent 进程退出：%w", waitErr)
	}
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
