//go:build windows

package terminal

import (
	"reflect"
	"strings"
	"testing"
)

// The default launch command must create no console window: the browser terminal
// is the primary surface, so opening a session must never pop a native window.
func TestDefaultWorkerCommandCreatesNoConsole(t *testing.T) {
	// An inherited value must not change the default: a manual launch is hidden
	// too, and the command must replace (not duplicate) the headless marker.
	t.Setenv("AGENTREPO_WORKER_STDIO", "0")

	cmd := hiddenConsoleCommand(`C:\AgentRepo\agentrepo.exe`, `C:\data\launches\abc.json`)
	if cmd.SysProcAttr == nil {
		t.Fatal("default worker command has no SysProcAttr")
	}
	if cmd.SysProcAttr.CreationFlags != createNoWindow {
		t.Fatalf("default worker flags = %#x, want CREATE_NO_WINDOW %#x", cmd.SysProcAttr.CreationFlags, createNoWindow)
	}
	if cmd.SysProcAttr.CreationFlags&createNewConsole != 0 {
		t.Fatalf("default worker must not create a console, flags=%#x", cmd.SysProcAttr.CreationFlags)
	}
	count := 0
	for _, pair := range cmd.Env {
		if strings.EqualFold(pair, "AGENTREPO_WORKER_STDIO=1") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("default worker env has %d headless markers, want exactly 1: %v", count, cmd.Env)
	}
	if cmd.Stdout != nil || cmd.Stderr != nil || cmd.Stdin != nil {
		t.Fatal("default worker must not inherit or pipe stdio; diagnostics belong in <data-dir>/logs")
	}
	if got, want := strings.Join(cmd.Args, " "), `C:\AgentRepo\agentrepo.exe __terminal C:\data\launches\abc.json`; got != want {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

// --native-terminal restores the old visible-console behaviour, including
// stripping an inherited headless marker so the window cannot be hidden.
func TestNativeTerminalCommandKeepsConsole(t *testing.T) {
	t.Setenv("AGENTREPO_WORKER_STDIO", "1")

	cmd := newConsoleCommand(`C:\AgentRepo\agentrepo.exe`, `C:\data\launches\abc.json`)
	if cmd.SysProcAttr == nil {
		t.Fatal("native worker command has no SysProcAttr")
	}
	if cmd.SysProcAttr.CreationFlags&createNewConsole == 0 {
		t.Fatalf("native worker command must create a console, flags=%#x", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow != 0 {
		t.Fatalf("native worker command must not suppress the console, flags=%#x", cmd.SysProcAttr.CreationFlags)
	}
	for _, pair := range cmd.Env {
		if strings.EqualFold(pair, "AGENTREPO_WORKER_STDIO=1") {
			t.Fatal("native worker command must not enable the headless stdio seam")
		}
	}
}

// New must wire the hidden opener by default; --native-terminal is the only
// place that swaps in OpenNative.
func TestNewDefaultsToHiddenOpener(t *testing.T) {
	m, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if m.Open == nil {
		t.Fatal("New left Manager.Open nil")
	}
	if reflect.ValueOf(m.Open).Pointer() != reflect.ValueOf(OpenHidden).Pointer() {
		t.Fatal("New must default to OpenHidden; visible consoles are opt-in")
	}
}
