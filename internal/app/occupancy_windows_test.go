//go:build windows

package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
)

func TestAcquireOccupiedCodexHashedNativeKey(t *testing.T) {
	home := t.TempDir()
	id := "01a18d6f-a029-7690-92fe-96476f11c38b"
	item := sessions.Session{ID: id, Agent: "codex", Key: sessions.Key("codex", id), Home: home}
	path := codex.WriterLockPath(home, id)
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
	defer syscall.CloseHandle(handle)
	started := false
	x := &runner.Executor{Start: func(context.Context, sessions.RunView) (runner.ManagedProcess, error) {
		started = true
		return nil, errors.New("unexpected start")
	}}
	p := runnerProtocol(Config{AgentConfig: AgentConfig{CodexHome: t.TempDir()}}, fixedSource{items: []sessions.Session{item}}, nil, x, nil)
	_, err = p.Acquire(context.Background(), sessions.RunView{DeviceID: "device", NativeKey: item.Key, Home: home, Agent: "codex"})
	var acquisition *runner.AcquisitionError
	if !errors.As(err, &acquisition) || started {
		t.Fatalf("occupied acquisition: started=%v err=%v", started, err)
	}
	f := acquisition.Failure
	if f.Reason != "native_busy" || f.ProcessState != "not_created" || f.SessionAcquired != "never" {
		t.Fatalf("invalid failure evidence: %+v", f)
	}

	// A matching digest in another home must not block the target run.
	_, err = p.Acquire(context.Background(), sessions.RunView{DeviceID: "device", NativeKey: item.Key, Home: t.TempDir(), Agent: "codex"})
	if !started || err == nil {
		t.Fatalf("other home affected acquisition: started=%v err=%v", started, err)
	}
}
