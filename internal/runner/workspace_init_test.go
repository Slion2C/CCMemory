package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/devices"
)

func writeInitFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceInitPreviewAndExecute(t *testing.T) {
	root := t.TempDir()
	writeInitFile(t, root, "main.go", "package main\n")
	writeInitFile(t, root, "sub/readme.md", "hello\n")
	writeInitFile(t, root, ".env", "SECRET=1\n")
	writeInitFile(t, root, "node_modules/pkg/index.js", "cache\n")
	writeInitFile(t, root, ".claude/settings.local.json", "{}\n")

	preview, err := inspectWorkspaceInit(context.Background(), root, devices.WorkspaceInit{Mode: "preview"})
	if err != nil {
		t.Fatal(err)
	}
	if preview.Exists || preview.Files != 2 || preview.TotalBytes == 0 {
		t.Fatalf("preview = %+v", preview)
	}
	joined := strings.Join(preview.Excluded, "\n")
	for _, want := range []string{".env", "node_modules", ".claude"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("preview excluded %q lacks %s", joined, want)
		}
	}

	result, err := inspectWorkspaceInit(context.Background(), root, devices.WorkspaceInit{
		Mode: "execute", Branch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Exists || result.Commit == "" || result.BranchResult != "main" {
		t.Fatalf("execute = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(root, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("gitignore written without opt-in: %v", err)
	}
	files, err := gitOutput(context.Background(), root, "ls-files")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(files, ".env") || strings.Contains(files, "node_modules") || strings.Contains(files, ".claude") {
		t.Fatalf("initial commit tracked excluded paths:\n%s", files)
	}
	if !strings.Contains(files, "main.go") || !strings.Contains(files, "sub/readme.md") {
		t.Fatalf("initial commit missed project files:\n%s", files)
	}

	again, err := inspectWorkspaceInit(context.Background(), root, devices.WorkspaceInit{Mode: "execute"})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Exists {
		t.Fatalf("second execute did not detect the repository: %+v", again)
	}
}

func TestWorkspaceInitRefusesEmptyWorkspace(t *testing.T) {
	root := t.TempDir()
	if _, err := inspectWorkspaceInit(context.Background(), root, devices.WorkspaceInit{Mode: "execute"}); err == nil {
		t.Fatal("empty workspace was initialized")
	}
}
