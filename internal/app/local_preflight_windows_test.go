//go:build windows

package app

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
)

func TestLocalPreflightRealWindowsHandleHashedKeyAndHome(t *testing.T) {
	m, cwd, home := localPreflightManager(t)
	key := sessions.Key("codex", preflightSessionID)
	path := codex.WriterLockPath(home, preflightSessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if handle != syscall.InvalidHandle {
			syscall.CloseHandle(handle)
		}
	}()
	m.SetPreflight(localSessionPreflight(agentcatalog.Default(), nil))
	opened := 0
	m.Open = func(string, string) error { opened++; return nil }
	_, err = m.Launch(key, "codex", preflightSessionID, cwd, home)
	if terminal.FailureReason(err) != "native_busy" || opened != 0 {
		t.Fatalf("held native thread: opened=%d err=%v", opened, err)
	}
	assertNoPreflightArtifacts(t, m)
	if err := syscall.CloseHandle(handle); err != nil {
		t.Fatal(err)
	}
	handle = syscall.InvalidHandle
	// The lock file remains; its existence alone must never count as busy.
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	launch, err := m.Launch(key, "codex", preflightSessionID, cwd, home)
	if err != nil || opened != 1 || launch.Key != key {
		t.Fatalf("retry after release: opened=%d launch=%+v err=%v", opened, launch, err)
	}
}

func TestLocalPreflightDoesNotProbeAnotherHome(t *testing.T) {
	m, cwd, home := localPreflightManager(t)
	other := t.TempDir()
	m.SetPreflight(localSessionPreflight(agentcatalog.Default(), func(path string) (bool, error) {
		if path != codex.WriterLockPath(home, preflightSessionID) || path == codex.WriterLockPath(other, preflightSessionID) {
			t.Fatalf("wrong native home: %s", path)
		}
		return false, nil
	}))
	m.Open = func(string, string) error { return nil }
	if _, err := m.Launch(sessions.Key("codex", preflightSessionID), "codex", preflightSessionID, cwd, home); err != nil {
		t.Fatal(err)
	}
}
