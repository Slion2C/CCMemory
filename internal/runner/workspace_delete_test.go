package runner

import (
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/devices"
)

func devicesForTest(id, path string) devices.WorkspaceDelete {
	return devices.WorkspaceDelete{RequestID: id, Path: path}
}

func TestWorkspaceDeleteRemovesOnlyTheNamedDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(filepath.Join(target, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "sub", "file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{DataDir: filepath.Join(dir, "runner-data")}
	result := c.handleWorkspaceDelete(devicesForTest("delete-1", target))
	if result.Error != "" || !result.Removed {
		t.Fatalf("delete result = %+v", result)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("target still exists: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("unrelated file removed: %v", err)
	}
}

func TestWorkspaceDeleteRefusesDataDirAndRelativePaths(t *testing.T) {
	dir := t.TempDir()
	c := &Client{DataDir: dir}
	if result := c.handleWorkspaceDelete(devicesForTest("data-dir", dir)); result.Error == "" || result.Removed {
		t.Fatalf("data dir delete = %+v", result)
	}
	if result := c.handleWorkspaceDelete(devicesForTest("relative", "relative/path")); result.Error == "" || result.Removed {
		t.Fatalf("relative delete = %+v", result)
	}
	if result := c.handleWorkspaceDelete(devicesForTest("missing", "")); result.Error == "" || result.Removed {
		t.Fatalf("empty delete = %+v", result)
	}
}
