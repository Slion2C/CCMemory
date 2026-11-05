//go:build windows

package worker

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aymanbagabas/go-pty"
	"golang.org/x/sys/windows"
)

// All console flag changes occur in disposable subprocesses, never the test
// runner or Harness. The PTY creation path is the same one used by runAgent.
func TestConPTYInterruptInheritance(t *testing.T) {
	for _, ignore := range []string{"0", "1"} {
		for _, reset := range []string{"0", "1"} {
			for _, group := range []string{"0", "1"} {
				t.Run("ignore="+ignore+"/reset="+reset+"/group="+group, func(t *testing.T) {
					cmd := exec.Command(selfExecutable(t), "-test.run=^TestConsoleInterruptMatrixProcess$")
					cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
					cmd.Env = append(os.Environ(), "AGENTREPO_CONSOLE_PROBE=parent", "PROBE_IGNORE="+ignore, "PROBE_RESET="+reset, "PROBE_GROUP="+group)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("matrix subprocess: %v\n%s", err, out)
					}
				})
			}
		}
	}
}

func TestConsoleInterruptMatrixProcess(t *testing.T) {
	role := os.Getenv("AGENTREPO_CONSOLE_PROBE")
	if role == "" {
		t.Skip("isolated console probe")
	}
	if role == "child" {
		interrupts := make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt)
		if os.Getenv("PROBE_RESET") == "1" {
			if err := configureFakeInterrupt(); err != nil {
				t.Fatal(err)
			}
		}
		fmt.Println("PROBE-READY")
		b := make([]byte, 1)
		n, err := os.Stdin.Read(b)
		fmt.Printf("PROBE-READ:%d:%v\n", n, err)
		select {
		case <-interrupts:
			fmt.Println("PROBE-SIGINT")
		case <-time.After(300 * time.Millisecond):
			fmt.Println("PROBE-IGNORED")
		}
		fmt.Println("PROBE-DONE")
		return
	}
	ignore := uintptr(0)
	if os.Getenv("PROBE_IGNORE") == "1" {
		ignore = 1
	}
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler")
	if ok, _, err := proc.Call(0, ignore); ok == 0 {
		t.Fatal(err)
	}
	p, err := pty.New()
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			p.Close()
		}
	}()
	cmd := p.Command(selfExecutable(t), "-test.run=^TestConsoleInterruptMatrixProcess$")
	cmd.Env = append(os.Environ(), "AGENTREPO_CONSOLE_PROBE=child")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if os.Getenv("PROBE_GROUP") == "1" {
		cmd.SysProcAttr.CreationFlags = windows.CREATE_NEW_PROCESS_GROUP
	}
	out := &lockedBuffer{}
	copied := make(chan struct{})
	go func() { io.Copy(out, p); close(copied) }()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitForOutput(t, out, "PROBE-READY")
	if _, err := p.Write([]byte{3}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	// Process exit does not mean ConPTY's trailing output has been read. Close
	// also closes the local output pipe, so wait for the child's final marker
	// before teardown can discard the READ/SIGINT/IGNORED diagnostics.
	waitForOutput(t, out, "PROBE-DONE")
	p.Close()
	closed = true
	<-copied
	text := out.String()
	wantSignal := os.Getenv("PROBE_RESET") == "1" || (ignore == 0 && os.Getenv("PROBE_GROUP") == "0")
	if strings.Contains(text, "PROBE-SIGINT") != wantSignal || !strings.Contains(text, "PROBE-READ:0:EOF") {
		t.Fatalf("want signal=%v, output=%q", wantSignal, text)
	}
}
