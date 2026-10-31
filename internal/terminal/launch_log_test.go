package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLaunchLogRotatesAndStaysBounded pins the "keep it small" requirement for
// worker diagnostics: an Agent that writes a lot of error text must not grow
// <data-dir>/logs/<id>.log without bound. Exactly one previous generation is
// kept, which is enough to diagnose the most recent launch.
func TestLaunchLogRotatesAndStaysBounded(t *testing.T) {
	t.Setenv("AGENTREPO_WORKER_STDIO", "")
	dir := t.TempDir()
	id := strings.Repeat("ab", 16)
	specPath := writeLaunchSpec(t, dir, Spec{ID: id})

	log := newLaunchLog(specPath, Spec{ID: id})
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
