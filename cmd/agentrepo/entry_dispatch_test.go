package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// The merged entry point must route `migrate` before parseArgs and must map
// its outcomes to exit codes. A regression here would either start a server
// for `migrate` or leave the PR #72 conversion unreachable.
func TestEntryDispatchMigrateExitCodes(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"help exits zero", []string{"migrate", "--help"}, 0},
		{"unsupported source exits one", []string{"migrate", "--from", "bogus", "--data-dir", filepath.Join(root, "d"), "--backup", filepath.Join(root, "b")}, 1},
		{"positional argument exits one", []string{"migrate", "extra"}, 1},
		{"missing offline source exits one", []string{"migrate", "--from", "pr72-rc", "--data-dir", filepath.Join(root, "absent"), "--backup", filepath.Join(root, "bak")}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runApplication(tc.args); got != tc.want {
				t.Fatalf("runApplication(%q) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
	// Refusals must not create the source or the backup directory.
	for _, path := range []string{filepath.Join(root, "absent"), filepath.Join(root, "bak"), filepath.Join(root, "d"), filepath.Join(root, "b")} {
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("refused migrate created %s", path)
		}
	}
}

// --version is handled by dispatchEntry before any startup callback. Unknown
// trailing arguments must return a usage code and must never reach startup.
func TestEntryDispatchVersionDoesNotStartApplication(t *testing.T) {
	started := false
	startup := func([]string) int { started = true; return 0 }
	if code := dispatchEntry([]string{"--version", "extra"}, io.Discard, io.Discard, startup); code != 2 {
		t.Fatalf("--version with extra argument returned %d, want 2", code)
	}
	if started {
		t.Fatal("version refusal fell through to application startup")
	}
	if code := dispatchEntry([]string{"--version"}, io.Discard, io.Discard, startup); code != 0 || started {
		t.Fatalf("--version returned %d started=%v, want 0 and no startup", code, started)
	}
}
