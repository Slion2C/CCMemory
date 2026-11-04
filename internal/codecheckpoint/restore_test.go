package codecheckpoint

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureSimple captures a small, clean repository and returns the package and its source.
func captureSimple(t *testing.T, id string) (Package, string) {
	t.Helper()
	repo := simpleRepo(t)
	writeFile(t, repo, "src/main.txt", "main\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "more")
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), id))
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	return pkg, repo
}

func flipByte(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0xff
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreRejectsExistingWorktreeDirectory(t *testing.T) {
	pkg, _ := captureSimple(t, "rx1")
	target := newRepo(t)
	testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
	existing := tmpDir(t)
	writeFile(t, existing, "user-work.txt", "mine\n")
	_, err := Restore(context.Background(), RestoreRequest{
		TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest, WorktreePath: existing,
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if got := readString(t, filepath.Join(existing, "user-work.txt")); got != "mine\n" {
		t.Fatalf("user file changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(existing, "keep.txt")); !os.IsNotExist(err) {
		t.Fatalf("snapshot content leaked into an existing directory")
	}
}

func TestRestoreRejectsWorktreeInsideTarget(t *testing.T) {
	pkg, _ := captureSimple(t, "rx2")
	target := newRepo(t)
	testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
	before := stateOf(t, target)
	_, err := Restore(context.Background(), RestoreRequest{
		TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest,
		WorktreePath: filepath.Join(target, "isolated"),
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	assertSameState(t, "target after rejected restore", before, stateOf(t, target))
}

func TestRestoreRejectsRelativeWorktreePath(t *testing.T) {
	pkg, _ := captureSimple(t, "rx3")
	target := newRepo(t)
	testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
	_, err := Restore(context.Background(), RestoreRequest{
		TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest, WorktreePath: "relative/wt",
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
}

func TestRestoreRejectsTamperedBundleWithoutTouchingTarget(t *testing.T) {
	pkg, _ := captureSimple(t, "rx4")
	tampered := filepath.Join(tmpDir(t), "rx4.bundle")
	data, err := os.ReadFile(pkg.BundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tampered, data, 0o644); err != nil {
		t.Fatal(err)
	}
	flipByte(t, tampered)

	target := newRepo(t)
	testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
	before := stateOf(t, target)
	wt := filepath.Join(tmpDir(t), "wt")
	_, err = Restore(context.Background(), RestoreRequest{
		TargetRoot: target, BundlePath: tampered, Manifest: pkg.Manifest, WorktreePath: wt,
	})
	if !errors.Is(err, ErrVerify) {
		t.Fatalf("err = %v, want ErrVerify", err)
	}
	if _, statErr := testGitRaw(target, nil, "rev-parse", "--verify", "-q", pkg.Manifest.RefName); statErr == nil {
		t.Fatalf("hidden ref was created from a tampered bundle")
	}
	if _, statErr := os.Stat(wt); !os.IsNotExist(statErr) {
		t.Fatalf("worktree was created for a tampered bundle")
	}
	assertSameState(t, "target after tampered restore", before, stateOf(t, target))
}

func TestRestoreRejectsConflictingHiddenRef(t *testing.T) {
	pkg, _ := captureSimple(t, "rx5")
	target := newRepo(t)
	testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
	other := testGit(t, target, "rev-parse", "HEAD")
	testGit(t, target, "update-ref", pkg.Manifest.RefName, other)
	_, err := Restore(context.Background(), RestoreRequest{
		TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest,
		WorktreePath: filepath.Join(tmpDir(t), "wt"),
	})
	if !errors.Is(err, ErrRefConflict) {
		t.Fatalf("err = %v, want ErrRefConflict", err)
	}
	if got := testGit(t, target, "rev-parse", pkg.Manifest.RefName); got != other {
		t.Fatalf("existing hidden ref was overwritten")
	}
}

func TestVerifyDetectsManifestOnDiskMismatch(t *testing.T) {
	pkg, _ := captureSimple(t, "vf1")
	m := pkg.Manifest
	m.Files[0].SHA256 = sha256Of("forged")
	err := Verify(context.Background(), Package{Manifest: m, BundlePath: pkg.BundlePath, ManifestPath: pkg.ManifestPath})
	if !errors.Is(err, ErrVerify) {
		t.Fatalf("in-memory manifest edit: err = %v, want ErrVerify", err)
	}
}

func TestVerifyDetectsBundleTamper(t *testing.T) {
	pkg, _ := captureSimple(t, "vf2")
	flipByte(t, pkg.BundlePath)
	if err := Verify(context.Background(), pkg); !errors.Is(err, ErrVerify) {
		t.Fatalf("err = %v, want ErrVerify", err)
	}
}

// TestVerifyDetectsForgedManifestWithGitObjects rewrites the manifest and its file on disk,
// so only the git objects can contradict it. The bundle hash still matches.
func TestVerifyDetectsForgedManifestWithGitObjects(t *testing.T) {
	pkg, _ := captureSimple(t, "vf3")
	m := pkg.Manifest
	m.Files[0].SHA256 = sha256Of("forged")
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pkg.ManifestPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	forged := Package{Manifest: m, BundlePath: pkg.BundlePath, ManifestPath: pkg.ManifestPath}
	if err := Verify(context.Background(), forged); !errors.Is(err, ErrVerify) {
		t.Fatalf("err = %v, want ErrVerify", err)
	}
}

func TestLoadManifestRejectsUnknownFieldsAndUnsafePaths(t *testing.T) {
	pkg, _ := captureSimple(t, "vf4")
	data, err := os.ReadFile(pkg.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	extra := strings.Replace(string(data), "{", "{\n  \"surprise\": 1,", 1)
	p := filepath.Join(tmpDir(t), "x.manifest.json")
	if err := os.WriteFile(p, []byte(extra), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(p); !errors.Is(err, ErrVerify) {
		t.Fatalf("unknown field: err = %v, want ErrVerify", err)
	}

	bad := pkg.Manifest
	bad.BundleFile = "../evil.bundle"
	if err := validateManifest(bad); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("bundle path escape: err = %v, want ErrUnsafePath", err)
	}
	bad = pkg.Manifest
	bad.Files = append([]FileEntry(nil), pkg.Manifest.Files...)
	bad.Files[0].Path = "/etc/passwd"
	if err := validateManifest(bad); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("absolute file path: err = %v, want ErrUnsafePath", err)
	}
	bad = pkg.Manifest
	bad.Files = append([]FileEntry(nil), pkg.Manifest.Files...)
	bad.Files[0].Path = ".git/hooks/pre-commit"
	if err := validateManifest(bad); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("git path: err = %v, want ErrUnsafePath", err)
	}
	bad = pkg.Manifest
	bad.Files = append([]FileEntry(nil), pkg.Manifest.Files...)
	bad.Files[0].Path = ".env"
	if err := validateManifest(bad); !errors.Is(err, ErrVerify) {
		t.Fatalf("policy-excluded path in snapshot: err = %v, want ErrVerify", err)
	}
}

func TestPushSendsOnlyCheckpointRefToExplicitRemote(t *testing.T) {
	ctx := context.Background()
	pkg, _ := captureSimple(t, "push1")

	remote := tmpDir(t) + "/remote.git"
	testGit(t, filepath.Dir(remote), "init", "-q", "--bare", remote)
	// Give the remote a branch and a tag. Push must leave both alone.
	seed := newRepo(t)
	testGit(t, seed, "commit", "-q", "--allow-empty", "-m", "seed")
	testGit(t, seed, "push", "-q", remote, "HEAD:refs/heads/main")
	testGit(t, seed, "tag", "v1")
	testGit(t, seed, "push", "-q", remote, "refs/tags/v1")
	headsBefore := testGit(t, remote, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/tags")

	if err := Push(ctx, PushRequest{
		BundlePath: pkg.BundlePath, Manifest: pkg.Manifest, Remote: remote, RemoteRef: pkg.Manifest.RefName,
	}); err != nil {
		t.Fatalf("push: %v", err)
	}
	if got := testGit(t, remote, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/tags"); got != headsBefore {
		t.Fatalf("heads or tags changed:\nbefore=%s\nafter=%s", headsBefore, got)
	}
	if got := testGit(t, remote, "rev-parse", pkg.Manifest.RefName); got != pkg.Manifest.SnapshotSHA {
		t.Fatalf("remote checkpoint ref = %s, want %s", got, pkg.Manifest.SnapshotSHA)
	}
	all := testGit(t, remote, "for-each-ref", "--format=%(refname)")
	for _, line := range strings.Split(all, "\n") {
		if !strings.HasPrefix(line, RefPrefix) && line != "refs/heads/main" && line != "refs/tags/v1" {
			t.Fatalf("unexpected remote ref %q", line)
		}
	}
}

func TestPushRejectsUnsafeRequests(t *testing.T) {
	ctx := context.Background()
	pkg, _ := captureSimple(t, "push2")
	base := PushRequest{BundlePath: pkg.BundlePath, Manifest: pkg.Manifest, Remote: tmpDir(t) + "/r.git", RemoteRef: pkg.Manifest.RefName}

	cases := map[string]PushRequest{}
	c := base
	c.Remote = ""
	cases["empty remote"] = c
	c = base
	c.Remote = "https://user:secret@example.invalid/r.git"
	cases["credentials in URL"] = c
	c = base
	c.Remote = "ext::sh -c touch"
	cases["ext helper"] = c
	c = base
	c.RemoteRef = "refs/heads/main"
	cases["heads ref"] = c
	c = base
	c.RemoteRef = "refs/tags/v1"
	cases["tags ref"] = c
	c = base
	c.RemoteRef = RefPrefix + "other"
	cases["ref not matching manifest"] = c

	for name, req := range cases {
		if err := Push(ctx, req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
}

func TestPushNeverFallsBackToOrigin(t *testing.T) {
	pkg, _ := captureSimple(t, "push3")
	// The bare name "origin" is a path here, not a remote. It must fail, not reach any remote.
	err := Push(context.Background(), PushRequest{
		BundlePath: pkg.BundlePath, Manifest: pkg.Manifest, Remote: "origin", RemoteRef: pkg.Manifest.RefName,
	})
	if err == nil {
		t.Fatal("push to unnamed remote succeeded")
	}
}
