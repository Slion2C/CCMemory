package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	terminal "agentrepo/internal/terminal"
)

// TestLaunchLogRotatesAndStaysBounded pins the "keep it small" requirement for
// worker diagnostics: an Agent that writes a lot of error text must not grow
// <data-dir>/logs/<id>.log without bound. Exactly one previous generation is
// kept, which is enough to diagnose the most recent launch.
func TestLaunchLogRotatesAndStaysBounded(t *testing.T) {
	t.Setenv("AGENTREPO_WORKER_STDIO", "")
	dir := t.TempDir()
	id := strings.Repeat("ab", 16)
	specPath := writeLaunchSpec(t, dir, terminal.Spec{ID: id})

	log := newLaunchLog(specPath, terminal.Spec{ID: id})
	defer log.Close()
	wantPath := filepath.Join(dir, "logs", id+".log")
	if log.path != wantPath {
		t.Fatalf("log path = %q, want %q", log.path, wantPath)
	}

	line := strings.Repeat("x", 1024)
	for i := 0; i < 100; i++ {
		log.printf("%s", line)
	}

	info, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("current log is missing: %v", err)
	}
	if info.Size() > launchLogLimit {
		t.Fatalf("log grew past the limit: %d > %d", info.Size(), launchLogLimit)
	}
	rotated, err := os.Stat(wantPath + ".1")
	if err != nil {
		t.Fatalf("rotated log is missing: %v", err)
	}
	if rotated.Size() == 0 || rotated.Size() > launchLogLimit {
		t.Fatalf("rotated log size = %d, want (0, %d]", rotated.Size(), launchLogLimit)
	}
}

// Hidden launches have no console window, so their diagnostics must still land
// in <data-dir>/logs/<id>.log instead of the null device. The headless seam only
// mirrors the same lines to stderr for the Playwright harness.
func TestLaunchLogStillWritesFileForHiddenWorker(t *testing.T) {
	t.Setenv("AGENTREPO_WORKER_STDIO", "1")
	dir := t.TempDir()
	id := strings.Repeat("cd", 16)
	specPath := writeLaunchSpec(t, dir, terminal.Spec{ID: id})

	log := newLaunchLog(specPath, terminal.Spec{ID: id})
	if log.path == "" {
		t.Fatal("hidden worker did not open a log file")
	}
	log.printf("隐藏模式诊断")
	log.Close()

	wantPath := filepath.Join(dir, "logs", id+".log")
	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("hidden worker log is missing: %v", err)
	}
	if !strings.Contains(string(data), "隐藏模式诊断") {
		t.Fatalf("hidden worker log does not carry the diagnostic:\n%s", data)
	}
}
