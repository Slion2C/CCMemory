//go:build windows

package terminal

import (
	"strings"
	"testing"
)

// A normal manual launch must keep the worker's native console: that window is
// where the user sees and operates the real Agent.
func TestNewConsoleCommandKeepsNativeWindow(t *testing.T) {
	// Even an inherited headless marker must not turn a manual launch invisible.
	t.Setenv("AGENTREPO_WORKER_STDIO", "1")

	cmd := newConsoleCommand(`C:\AgentRepo\agentrepo.exe`, `C:\data\launches\abc.json`)
	if cmd.SysProcAttr == nil {
		t.Fatal("normal worker command has no SysProcAttr")
	}
	if cmd.SysProcAttr.CreationFlags&createNewConsole == 0 {
		t.Fatalf("normal worker command must create a native console, flags=%#x", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow != 0 {
		t.Fatalf("normal worker command must not suppress the console, flags=%#x", cmd.SysProcAttr.CreationFlags)
	}
	for _, pair := range cmd.Env {
		if strings.EqualFold(pair, "AGENTREPO_WORKER_STDIO=1") {
			t.Fatal("normal worker command must not enable the headless stdio seam")
		}
	}
	if got, want := strings.Join(cmd.Args, " "), `C:\AgentRepo\agentrepo.exe __terminal C:\data\launches\abc.json`; got != want {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

// The test-only hidden command must not create any console window and must run
// the existing headless stdio seam, while replacing any inherited env value so
// the worker cannot accidentally open a console.
func TestHiddenConsoleCommandCreatesNoWindowAndUsesHeadlessStdio(t *testing.T) {
	t.Setenv("AGENTREPO_WORKER_STDIO", "0")

	cmd := hiddenConsoleCommand(`C:\AgentRepo\agentrepo.exe`, `C:\data\launches\abc.json`)
	if cmd.SysProcAttr == nil {
		t.Fatal("hidden worker command has no SysProcAttr")
	}
	if cmd.SysProcAttr.CreationFlags != createNoWindow {
		t.Fatalf("hidden worker flags = %#x, want CREATE_NO_WINDOW %#x", cmd.SysProcAttr.CreationFlags, createNoWindow)
	}
	if cmd.SysProcAttr.CreationFlags&createNewConsole != 0 {
		t.Fatalf("hidden worker must not create a console, flags=%#x", cmd.SysProcAttr.CreationFlags)
	}
	count := 0
	for _, pair := range cmd.Env {
		if strings.EqualFold(pair, "AGENTREPO_WORKER_STDIO=1") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("hidden worker env has %d headless markers, want exactly 1: %v", count, cmd.Env)
	}
	if cmd.Stdout != nil || cmd.Stderr != nil || cmd.Stdin != nil {
		t.Fatal("hidden worker must use the null device instead of piped or inherited stdio")
	}
}
