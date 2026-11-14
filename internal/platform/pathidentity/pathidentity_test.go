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

func TestSameExistingRequiresPhysicalIdentity(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "Real")
	other := filepath.Join(root, "other")
	for _, path := range []string{real, other} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(root, "missing")
	if pathidentity.SameExisting(missing, missing) || pathidentity.SameExisting(real, other) {
		t.Fatal("missing or distinct directories matched")
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil || !pathidentity.SameExisting(real, resolved) {
		t.Fatalf("resolved spelling changed identity: %v", err)
	}
	lower := filepath.Join(root, "real")
	if runtime.GOOS == "windows" {
		if !pathidentity.SameExisting(real, lower) {
			t.Fatal("Windows case alias differed")
		}
	} else {
		if err := os.Mkdir(lower, 0o700); err != nil {
			t.Fatal(err)
		}
		if pathidentity.SameExisting(real, lower) {
			t.Fatal("distinct case-sensitive directories matched")
		}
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
