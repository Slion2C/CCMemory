package codecheckpoint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// simpleRepo commits one file and returns the repository.
func simpleRepo(t *testing.T) string {
	t.Helper()
	repo := newRepo(t)
	writeFile(t, repo, "keep.txt", "keep\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "base")
	return repo
}

func outputIsEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("a failed capture published or left files: %v", names)
	}
}

func captureReq(repo string, out string, id string) CaptureRequest {
	return CaptureRequest{SourceRoot: repo, OutputDir: out, CheckpointID: id}
}

func TestCaptureRejectsLFSPointerContent(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, "model.bin", "version https://git-lfs.github.com/spec/v1\noid sha256:abc\nsize 10\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "pointer")
	out := tmpDir(t)
	_, err := Capture(context.Background(), captureReq(repo, out, "lfs1"))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureRejectsLFSAttributeRouting(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	writeFile(t, repo, "weights.bin", "real bytes\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "lfs attr")
	out := tmpDir(t)
	_, err := Capture(context.Background(), captureReq(repo, out, "lfs2"))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureRejectsSubmodule(t *testing.T) {
	repo := simpleRepo(t)
	head := testGit(t, repo, "rev-parse", "HEAD")
	testGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",vendor/lib")
	testGit(t, repo, "commit", "-q", "-m", "gitlink")
	out := tmpDir(t)
	_, err := Capture(context.Background(), captureReq(repo, out, "sub1"))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureRejectsNestedRepository(t *testing.T) {
	repo := simpleRepo(t)
	nested := filepath.Join(repo, "nested")
	testGit(t, repo, "init", "-q", nested)
	out := tmpDir(t)
	_, err := Capture(context.Background(), captureReq(repo, out, "nest1"))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
}

func TestCaptureEnforcesLimits(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, "big.txt", strings.Repeat("x", 100))
	out := tmpDir(t)

	req := captureReq(repo, out, "lim1")
	req.Limits = Limits{MaxFileBytes: 10}
	if _, err := Capture(context.Background(), req); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("per-file limit: err = %v, want ErrTooLarge", err)
	}

	req = captureReq(repo, out, "lim2")
	req.Limits = Limits{MaxTotalBytes: 20}
	if _, err := Capture(context.Background(), req); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("total limit: err = %v, want ErrTooLarge", err)
	}

	req = captureReq(repo, out, "lim3")
	req.Limits = Limits{MaxFiles: 1}
	if _, err := Capture(context.Background(), req); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("file-count limit: err = %v, want ErrTooLarge", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureRejectsUntrackedSymlink(t *testing.T) {
	repo := simpleRepo(t)
	outside := tmpDir(t)
	secret := filepath.Join(outside, "secret.txt")
	writeFile(t, outside, "secret.txt", "outside\n")
	if err := os.Symlink(secret, filepath.Join(repo, "link.txt")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	out := tmpDir(t)
	_, err := Capture(context.Background(), captureReq(repo, out, "link1"))
	if !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("err = %v, want ErrUnsafePath", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureRejectsSymlinkedDirectory(t *testing.T) {
	repo := simpleRepo(t)
	outside := tmpDir(t)
	writeFile(t, outside, "x.txt", "outside\n")
	makeDirLink(t, outside, filepath.Join(repo, "linkdir"))
	out := tmpDir(t)
	_, err := Capture(context.Background(), captureReq(repo, out, "link2"))
	if !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("err = %v, want ErrUnsafePath", err)
	}
}

func TestCaptureRejectsOutputInsideSource(t *testing.T) {
	repo := simpleRepo(t)
	_, err := Capture(context.Background(), captureReq(repo, filepath.Join(repo, "out"), "in1"))
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "out")); !os.IsNotExist(statErr) {
		t.Fatalf("output directory was created inside the source")
	}
}

func TestCaptureRejectsExistingCheckpointID(t *testing.T) {
	repo := simpleRepo(t)
	out := tmpDir(t)
	if _, err := Capture(context.Background(), captureReq(repo, out, "dup")); err != nil {
		t.Fatal(err)
	}
	if _, err := Capture(context.Background(), captureReq(repo, out, "dup")); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("second capture err = %v, want ErrInvalidRequest", err)
	}
}

func TestCaptureGuardAbortsWithoutPublishing(t *testing.T) {
	repo := simpleRepo(t)
	out := tmpDir(t)
	req := captureReq(repo, out, "guard1")
	req.Guard = func(context.Context) error { return errors.New("writer still active") }
	_, err := Capture(context.Background(), req)
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	outputIsEmpty(t, out)
}

// TestCaptureDetectsContentChangeWithRestoredMtime rewrites a file during the read window
// with the same size and resets its mtime. Only the content hash can catch this.
func TestCaptureDetectsContentChangeWithRestoredMtime(t *testing.T) {
	repo := simpleRepo(t)
	mtime := time.Date(2023, 5, 6, 7, 8, 9, 0, time.UTC)
	path := filepath.Join(repo, "keep.txt")
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	out := tmpDir(t)
	hooks := captureHooks{afterRead: func(rel string) {
		if rel != "keep.txt" {
			return
		}
		if err := os.WriteFile(path, []byte("KEEP.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}}
	_, err := capture(context.Background(), captureReq(repo, out, "race1"), hooks)
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureDetectsHEADMovingDuringCapture(t *testing.T) {
	repo := simpleRepo(t)
	out := tmpDir(t)
	fired := false
	hooks := captureHooks{afterRead: func(string) {
		if fired {
			return
		}
		fired = true
		testGit(t, repo, "commit", "-q", "--allow-empty", "-m", "moved")
	}}
	_, err := capture(context.Background(), captureReq(repo, out, "head1"), hooks)
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureDetectsIndexChangeDuringCapture(t *testing.T) {
	repo := simpleRepo(t)
	out := tmpDir(t)
	fired := false
	hooks := captureHooks{afterRead: func(string) {
		if fired {
			return
		}
		fired = true
		writeFile(t, repo, "staged-late.txt", "late\n")
		testGit(t, repo, "add", "staged-late.txt")
	}}
	_, err := capture(context.Background(), captureReq(repo, out, "idx1"), hooks)
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureDetectsNewUntrackedFileDuringCapture(t *testing.T) {
	repo := simpleRepo(t)
	out := tmpDir(t)
	fired := false
	hooks := captureHooks{afterRead: func(string) {
		if fired {
			return
		}
		fired = true
		writeFile(t, repo, "appeared.txt", "new\n")
	}}
	_, err := capture(context.Background(), captureReq(repo, out, "untr1"), hooks)
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureUserExcludePatterns(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, "scratch/one.txt", "1\n")
	writeFile(t, repo, "tmp/notes.tmp", "2\n")
	out := tmpDir(t)
	req := captureReq(repo, out, "pol1")
	req.Exclude = ExcludePolicy{Extra: []string{"scratch/", "*.tmp"}}
	pkg, err := Capture(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"scratch/one.txt", "tmp/notes.tmp"} {
		if reason, ok := exclusionOf(pkg.Manifest, p); !ok || reason != ReasonUserPattern {
			t.Fatalf("%s: exclusion = (%q, %v), want user-pattern", p, reason, ok)
		}
	}
	if len(pkg.Manifest.Exclude.Extra) != 2 {
		t.Fatalf("policy not recorded in manifest: %+v", pkg.Manifest.Exclude)
	}
}

func TestCaptureRejectsInvalidIdentifiers(t *testing.T) {
	repo := simpleRepo(t)
	out := tmpDir(t)
	for _, id := range []string{"", "../escape", "a..b", "x.lock", "has space", ".hidden"} {
		if _, err := Capture(context.Background(), captureReq(repo, out, id)); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("id %q: err = %v, want ErrInvalidRequest", id, err)
		}
	}
	outputIsEmpty(t, out)
}
