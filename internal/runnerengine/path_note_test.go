package runnerengine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/terminal"
)

func TestWriteManagedPathNoteRecordsOnlyRealMoves(t *testing.T) {
	dataDir := t.TempDir()
	home := filepath.Join(dataDir, "runner", "homes", "hub-lineage", "claude")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedPathNote(dataDir, home, `E:\src\demo`, `E:\dst\demo`); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(home, terminal.PathNoteFileName))
	if err != nil {
		t.Fatal(err)
	}
	note := string(raw)
	for _, want := range []string{
		`源工作目录：E:\src\demo`,
		`当前工作目录：E:\dst\demo`,
		"请以当前工作目录为准",
	} {
		if !strings.Contains(note, want) {
			t.Fatalf("路径说明缺少 %q：\n%s", want, note)
		}
	}

	// Returning to the original path clears the stale mapping.
	if err := writeManagedPathNote(dataDir, home, `E:\dst\demo`, `E:\dst\demo`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, terminal.PathNoteFileName)); !os.IsNotExist(err) {
		t.Fatalf("matching paths left a stale note: %v", err)
	}
}

func TestWriteManagedPathNoteNeverTouchesARealHome(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir() // outside <data>/runner/homes
	if err := writeManagedPathNote(dataDir, home, "/src/demo", "/dst/demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, terminal.PathNoteFileName)); !os.IsNotExist(err) {
		t.Fatalf("real home was written: %v", err)
	}
}
