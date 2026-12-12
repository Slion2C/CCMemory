package codecheckpoint

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeDirFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDirectoryCaptureAndRestore(t *testing.T) {
	source := t.TempDir()
	writeDirFile(t, source, "README.md", "# demo\n")
	writeDirFile(t, source, "sub/a.txt", "alpha\n")
	writeDirFile(t, source, "node_modules/pkg/index.js", "ignored\n")
	writeDirFile(t, source, ".env", "SECRET=1\n")
	writeDirFile(t, source, ".claude/settings.local.json", "{}\n")
	script := writeDirFile(t, source, "run.sh", "#!/bin/sh\necho hi\n")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(script, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pkg, err := Capture(context.Background(), CaptureRequest{
		SourceRoot:   source,
		OutputDir:    t.TempDir(),
		CheckpointID: "ckpt-dir-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Manifest.Kind != KindDirectory || pkg.Manifest.SourceHEAD != "" {
		t.Fatalf("manifest = %+v", pkg.Manifest)
	}
	var paths []string
	for _, f := range pkg.Manifest.Files {
		paths = append(paths, f.Path)
	}
	if got := strings.Join(paths, ","); got != "README.md,run.sh,sub/a.txt" {
		t.Fatalf("files = %s", got)
	}
	reasons := map[string]string{}
	for _, ex := range pkg.Manifest.Excluded {
		reasons[ex.Path] = ex.Reason
	}
	if reasons[".env"] != ReasonSensitiveEnv {
		t.Fatalf(".env reason = %q", reasons[".env"])
	}
	if reasons["node_modules"] != ReasonCache {
		t.Fatalf("node_modules reason = %q", reasons["node_modules"])
	}
	if reasons[".claude"] != ReasonAgentRuntime {
		t.Fatalf(".claude reason = %q", reasons[".claude"])
	}
	if _, err := os.Stat(filepath.Join(source, ".git")); !os.IsNotExist(err) {
		t.Fatalf("capture created .git in the source: %v", err)
	}

	target := filepath.Join(t.TempDir(), "restored")
	n, err := RestoreDirectory(context.Background(), RestoreDirectoryRequest{
		Target: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("restored %d files", n)
	}
	for rel, want := range map[string]string{
		"README.md": "# demo\n",
		"sub/a.txt": "alpha\n",
		"run.sh":    "#!/bin/sh\necho hi\n",
	} {
		raw, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != want {
			t.Fatalf("%s = %q", rel, raw)
		}
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); !os.IsNotExist(err) {
		t.Fatalf("restore created .git: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(target, "run.sh"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("run.sh lost its executable bit: %v", info.Mode())
		}
	}
}

func TestDirectoryRestoreRefusesNonEmptyTarget(t *testing.T) {
	source := t.TempDir()
	writeDirFile(t, source, "a.txt", "alpha\n")
	pkg, err := Capture(context.Background(), CaptureRequest{
		SourceRoot: source, OutputDir: t.TempDir(), CheckpointID: "ckpt-dir-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	writeDirFile(t, target, "existing.txt", "keep me\n")
	if _, err := RestoreDirectory(context.Background(), RestoreDirectoryRequest{
		Target: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest,
	}); err == nil {
		t.Fatal("non-empty target was overwritten")
	}
	raw, err := os.ReadFile(filepath.Join(target, "existing.txt"))
	if err != nil || string(raw) != "keep me\n" {
		t.Fatalf("existing target was modified: %q %v", raw, err)
	}
}

func TestDirectoryCaptureRejectsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	source := t.TempDir()
	writeDirFile(t, source, "a.txt", "alpha\n")
	if err := os.Symlink(filepath.Join(source, "a.txt"), filepath.Join(source, "link.txt")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	_, err := Capture(context.Background(), CaptureRequest{
		SourceRoot: source, OutputDir: t.TempDir(), CheckpointID: "ckpt-dir-3",
	})
	if err == nil || !strings.Contains(err.Error(), "link or special file") {
		t.Fatalf("symlink capture err = %v", err)
	}
}
