package pathidentity_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"agentrepo/internal/platform/pathidentity"
)

func TestSameNativeAndNormalize(t *testing.T) {
	if pathidentity.SameNative("", "") {
		t.Fatal("empty paths matched")
	}
	if !pathidentity.SameNative(filepath.Join("a", "b"), filepath.Join("a", ".", "b")) {
		t.Fatal("cleaned paths differed")
	}
	if runtime.GOOS == "windows" {
		if !pathidentity.SameNative(`C:\Work\Repo`, `c:\work\repo`) {
			t.Fatal("Windows paths should compare case-insensitively")
		}
		if got := pathidentity.NormalizeNative(`\\?\C:\Work\Repo`); got != `C:\Work\Repo` {
			t.Fatalf("long path normalized to %q", got)
		}
	}
}

func TestSameHomeResolvesSymlinks(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if !pathidentity.SameHome(real, real) {
		t.Fatal("same home differed")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if !pathidentity.SameHome(real, link) {
		t.Fatal("symlinked home differed")
	}
}

func TestCanonicalHomeAndWorkspace(t *testing.T) {
	root := t.TempDir()
	if pathidentity.CanonicalHome(root) == "" {
		t.Fatal("canonical home empty")
	}
	if got := pathidentity.Workspace(`C:\Repo\`); got != "c:/repo" {
		t.Fatalf("workspace key = %q", got)
	}
	if got := pathidentity.Workspace(`/tmp/Repo/`); got != "/tmp/Repo" {
		t.Fatalf("unix workspace key = %q", got)
	}
}
