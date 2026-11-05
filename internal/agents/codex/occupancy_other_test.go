//go:build !windows

package codex

import (
	"os"
	"syscall"
	"testing"
)

// holdWriterLock takes an exclusive flock the way Codex does, so WriterHold can see it.
func holdWriterLock(t *testing.T, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("hold writer lock: %v", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		t.Fatalf("flock: %v", err)
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }
}

func TestWriterHoldSeesExclusiveHolder(t *testing.T) {
	dir := t.TempDir()
	path := WriterLockPath(dir, "01a1a9f7-0000-4000-8000-000000000000")
	if path == "" {
		t.Fatal("writer lock path is empty")
	}
	if err := os.MkdirAll(dir+"/thread-writer-locks", 0o700); err != nil {
		t.Fatal(err)
	}

	if held, err := WriterHold(path); held || err != nil {
		t.Fatalf("missing lock file: held=%v err=%v", held, err)
	}

	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if held, err := WriterHold(path); held || err != nil {
		t.Fatalf("free lock file: held=%v err=%v", held, err)
	}

	release := holdWriterLock(t, path)
	if held, err := WriterHold(path); !held || err != nil {
		release()
		t.Fatalf("held lock file: held=%v err=%v", held, err)
	}
	release()
	if held, err := WriterHold(path); held || err != nil {
		t.Fatalf("released lock file: held=%v err=%v", held, err)
	}
}
