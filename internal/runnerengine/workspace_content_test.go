package runnerengine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDirectoryWorkspaceContentSkipsRuntimeAndCacheDirs(t *testing.T) {
	root := t.TempDir()
	write := func(rel string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt")
	write("sub/b.txt")
	write(".env")
	write("node_modules/pkg/index.js")
	write(".claude/settings.local.json")

	files, empty := directoryWorkspaceContent(root)
	if empty || files != 2 {
		t.Fatalf("content = %d empty=%v, want 2/false", files, empty)
	}
	emptyDir := t.TempDir()
	if files, empty := directoryWorkspaceContent(emptyDir); !empty || files != 0 {
		t.Fatalf("empty dir = %d/%v", files, empty)
	}
}
