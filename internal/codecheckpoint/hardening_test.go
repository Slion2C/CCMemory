package codecheckpoint

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// makeDirLink creates a directory link. On Windows it is a junction, which needs no special
// privilege, so the test always runs. On Unix it is a symlink.
func makeDirLink(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("create junction %s: %v: %s", link, err, out)
		}
	} else if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink %s: %v", link, err)
	}
	// Remove the link before tmpDir cleanup, so the cleanup never walks through it.
	t.Cleanup(func() { _ = os.Remove(link) })
}

// restoreFresh restores pkg into a new target repository and returns the worktree path.
func restoreFresh(t *testing.T, pkg Package) string {
	t.Helper()
	target := newRepo(t)
	testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
	wt := filepath.Join(tmpDir(t), "wt")
	if _, err := Restore(context.Background(), RestoreRequest{
		TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest, WorktreePath: wt,
	}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	return wt
}

// restoreWithTarget builds a target repository, runs setup on it, and restores pkg into it.
// It returns the worktree path and the restore error.
func restoreWithTarget(t *testing.T, pkg Package, setup func(target string)) (string, error) {
	t.Helper()
	target := newRepo(t)
	testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
	setup(target)
	wt := filepath.Join(tmpDir(t), "wt")
	_, err := Restore(context.Background(), RestoreRequest{
		TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest, WorktreePath: wt,
	})
	return wt, err
}

func copyManifest(m Manifest) Manifest {
	c := m
	c.Files = append([]FileEntry(nil), m.Files...)
	return c
}

func forwardSlash(p string) string { return filepath.ToSlash(p) }

// --- 1. OutputDir links ---

func TestOutputDirLinkIntoSourceRejected(t *testing.T) {
	repo := simpleRepo(t)
	before := stateOf(t, repo)
	holder := tmpDir(t)
	cases := map[string]string{
		"junction to source root, parent of output": filepath.Join(holder, "j-root"),
		"junction to git dir, parent of output":     filepath.Join(holder, "j-git"),
	}
	makeDirLink(t, repo, filepath.Join(holder, "j-root"))
	makeDirLink(t, filepath.Join(repo, ".git"), filepath.Join(holder, "j-git"))

	out := map[string]string{
		"junction to source root, parent of output": filepath.Join(holder, "j-root", "out"),
		"junction to git dir, parent of output":     filepath.Join(holder, "j-git", "out"),
	}
	i := 0
	for name := range cases {
		i++
		_, err := Capture(context.Background(), captureReq(repo, out[name], "lk"+string(rune('a'+i))))
		if !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("%s: err = %v, want ErrUnsafePath", name, err)
		}
	}
	assertSameState(t, "source after rejected output links", before, stateOf(t, repo))
	if _, err := os.Stat(filepath.Join(repo, "out")); !os.IsNotExist(err) {
		t.Fatalf("an output directory was created inside the source")
	}
}

func TestOutputDirItselfLinkRejected(t *testing.T) {
	repo := simpleRepo(t)
	holder := tmpDir(t)
	elsewhere := tmpDir(t)
	makeDirLink(t, repo, filepath.Join(holder, "into-source"))
	makeDirLink(t, elsewhere, filepath.Join(holder, "to-elsewhere"))
	for _, out := range []string{filepath.Join(holder, "into-source"), filepath.Join(holder, "to-elsewhere")} {
		if _, err := Capture(context.Background(), captureReq(repo, out, "leaf1")); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("OutputDir %s: err = %v, want ErrUnsafePath", filepath.Base(out), err)
		}
	}
	outputIsEmpty(t, elsewhere)
}

// --- 2. Manifest limits, bounded decoding, path collisions ---

func TestManifestLimitsRejectedBeforeAnyWrite(t *testing.T) {
	pkg, _ := captureSimple(t, "lim-restore")
	tamper := map[string]func(m *Manifest){
		"declared file limit below file size": func(m *Manifest) { m.Limits.MaxFileBytes = 1 },
		"file size above declared limit": func(m *Manifest) {
			m.Files[0].Size = 1 << 40
		},
		"declared limit above absolute ceiling": func(m *Manifest) { m.Limits.MaxFileBytes = MaxAllowedFileBytes + 1 },
		"file count above declared limit":       func(m *Manifest) { m.Limits.MaxFiles = 1 },
		"total above declared limit":            func(m *Manifest) { m.Limits.MaxTotalBytes = 1 },
	}
	for name, mutate := range tamper {
		m := copyManifest(pkg.Manifest)
		mutate(&m)
		target := newRepo(t)
		testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
		before := stateOf(t, target)
		wt := filepath.Join(tmpDir(t), "wt")
		_, err := Restore(context.Background(), RestoreRequest{
			TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: m, WorktreePath: wt,
		})
		if !errors.Is(err, ErrTooLarge) && !errors.Is(err, ErrVerify) {
			t.Fatalf("%s: restore err = %v, want ErrTooLarge or ErrVerify", name, err)
		}
		if _, statErr := os.Stat(wt); !os.IsNotExist(statErr) {
			t.Fatalf("%s: worktree was created", name)
		}
		assertSameState(t, name+": target", before, stateOf(t, target))
		if _, verr := testGitRaw(target, nil, "rev-parse", "--verify", "-q", m.RefName); verr == nil {
			t.Fatalf("%s: hidden ref was imported", name)
		}
		if err := Verify(context.Background(), Package{Manifest: m, BundlePath: pkg.BundlePath, ManifestPath: pkg.ManifestPath}); err == nil {
			t.Fatalf("%s: Verify accepted the tampered manifest", name)
		}
	}
}

func TestRestorePolicyCapsManifestLimits(t *testing.T) {
	pkg, _ := captureSimple(t, "lim-policy")
	target := newRepo(t)
	testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
	before := stateOf(t, target)
	wt := filepath.Join(tmpDir(t), "wt")
	_, err := Restore(context.Background(), RestoreRequest{
		TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: pkg.Manifest, WorktreePath: wt,
		Limits: Limits{MaxFileBytes: 4},
	})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	assertSameState(t, "target", before, stateOf(t, target))
}

func TestCaptureRejectsRequestLimitsAboveCeiling(t *testing.T) {
	repo := simpleRepo(t)
	_, err := Capture(context.Background(), CaptureRequest{
		SourceRoot: repo, OutputDir: tmpDir(t), CheckpointID: "ceil1",
		Limits: Limits{MaxFileBytes: MaxAllowedFileBytes + 1},
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
}

func TestLoadManifestBoundedAndStrict(t *testing.T) {
	pkg, _ := captureSimple(t, "bound1")
	valid, err := os.ReadFile(pkg.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := tmpDir(t)
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	if _, err := LoadManifest(write("big.json", bytes.Repeat([]byte(" "), maxManifestBytes+1))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized manifest: err = %v, want ErrTooLarge", err)
	}
	trailing := append(append([]byte{}, valid...), []byte("{}")...)
	if _, err := LoadManifest(write("two.json", trailing)); !errors.Is(err, ErrVerify) {
		t.Fatalf("second JSON object: err = %v, want ErrVerify", err)
	}
	garbage := append(append([]byte{}, valid...), []byte("garbage")...)
	if _, err := LoadManifest(write("garbage.json", garbage)); !errors.Is(err, ErrVerify) {
		t.Fatalf("trailing garbage: err = %v, want ErrVerify", err)
	}
	spaced := append(append([]byte{}, valid...), []byte("\n\n  ")...)
	if _, err := LoadManifest(write("spaced.json", spaced)); err != nil {
		t.Fatalf("trailing whitespace should be accepted: %v", err)
	}
}

func TestManifestCaseAndFileDirectoryCollisionsRejected(t *testing.T) {
	pkg, _ := captureSimple(t, "coll1")
	base := pkg.Manifest.Files[0]
	cases := map[string][]string{
		"case-only collision": {"A.txt", "a.txt"},
		"file and directory":  {"dir", "dir/x"},
		"file and dir case":   {"Dir", "dir/x"},
	}
	for name, paths := range cases {
		m := copyManifest(pkg.Manifest)
		m.Files = nil
		for _, p := range paths {
			f := base
			f.Path = p
			m.Files = append(m.Files, f)
		}
		target := newRepo(t)
		testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
		before := stateOf(t, target)
		wt := filepath.Join(tmpDir(t), "wt")
		_, err := Restore(context.Background(), RestoreRequest{
			TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: m, WorktreePath: wt,
		})
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("%s: err = %v, want ErrUnsupported", name, err)
		}
		if _, statErr := os.Stat(wt); !os.IsNotExist(statErr) {
			t.Fatalf("%s: worktree written before validation", name)
		}
		assertSameState(t, name+": target", before, stateOf(t, target))
	}
}

func TestManifestWindowsUnsafeNamesRejectedBeforeWrite(t *testing.T) {
	pkg, _ := captureSimple(t, "ntfs1")
	base := pkg.Manifest.Files[0]
	for _, p := range []string{"a:stream", "CON.txt", "name.", "GIT~1/x", "x<y", "tail ", "ctrl\x01"} {
		m := copyManifest(pkg.Manifest)
		m.Files = []FileEntry{base}
		m.Files[0].Path = p
		target := newRepo(t)
		testGit(t, target, "commit", "-q", "--allow-empty", "-m", "base")
		before := stateOf(t, target)
		wt := filepath.Join(tmpDir(t), "wt")
		_, err := Restore(context.Background(), RestoreRequest{
			TargetRoot: target, BundlePath: pkg.BundlePath, Manifest: m, WorktreePath: wt,
		})
		if !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("path %q: err = %v, want ErrUnsafePath", p, err)
		}
		if _, statErr := os.Stat(wt); !os.IsNotExist(statErr) {
			t.Fatalf("path %q: worktree written", p)
		}
		assertSameState(t, "target for "+p, before, stateOf(t, target))
	}
}

// --- 3. Executable mode ---

func TestCaptureExecutableModeFollowsWorkingFileOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no execute bits; TestCaptureExecutableModeWindowsIndexSemantics covers it")
	}
	repo := simpleRepo(t)
	writeFile(t, repo, "run.sh", "echo run\n")
	writeFile(t, repo, "tool.sh", "echo tool\n")
	if err := os.Chmod(filepath.Join(repo, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "scripts")
	if got := testGit(t, repo, "ls-files", "-s", "run.sh"); !strings.HasPrefix(got, "100755") {
		t.Fatalf("index mode of run.sh = %q, want 100755", got)
	}
	// Unstaged chmod: the index still says 100755, but the working file is no longer executable.
	if err := os.Chmod(filepath.Join(repo, "run.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	// And the other way: a file the index records as 100644 is executable on disk now.
	if err := os.Chmod(filepath.Join(repo, "tool.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "mode1"))
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if got := fileByPath(t, pkg.Manifest, "run.sh").Mode; got != "100644" {
		t.Fatalf("run.sh mode = %s, want 100644 from the working file", got)
	}
	if got := fileByPath(t, pkg.Manifest, "tool.sh").Mode; got != "100755" {
		t.Fatalf("tool.sh mode = %s, want 100755 from the working file", got)
	}
	if err := Verify(context.Background(), pkg); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

func TestCaptureDetectsExecutableBitChangeDuringCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not toggle execute bits on Windows")
	}
	repo := simpleRepo(t)
	out := tmpDir(t)
	fired := false
	hooks := captureHooks{afterRead: func(rel string) {
		if rel == "keep.txt" && !fired {
			fired = true
			if err := os.Chmod(filepath.Join(repo, "keep.txt"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}}
	_, err := capture(context.Background(), captureReq(repo, out, "mode2"), hooks)
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureExecutableModeWindowsIndexSemantics(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("this test checks the Windows rule; the Unix rule is in TestCaptureExecutableModeFollowsWorkingFileOnUnix")
	}
	repo := simpleRepo(t)
	writeFile(t, repo, "run.sh", "echo run\n")
	writeFile(t, repo, "plain.txt", "plain\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "update-index", "--chmod=+x", "run.sh")
	testGit(t, repo, "commit", "-q", "-m", "scripts")
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "wmode1"))
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if got := fileByPath(t, pkg.Manifest, "run.sh").Mode; got != "100755" {
		t.Fatalf("run.sh mode = %s, want the index value 100755 on Windows", got)
	}
	if got := fileByPath(t, pkg.Manifest, "plain.txt").Mode; got != "100644" {
		t.Fatalf("plain.txt mode = %s, want 100644", got)
	}
}

// --- 4. Global excludes, read without running hooks or filters ---

func TestCaptureUsesGlobalExcludesWithoutRunningHooks(t *testing.T) {
	repo := simpleRepo(t)
	home := tmpDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	globalIgnore := filepath.Join(home, "global-ignore")
	writeFile(t, home, "global-ignore", "global-cache.txt\n")
	hooks := filepath.Join(home, "hooks")
	marker := filepath.Join(home, "hook-ran.txt")
	writeFile(t, home, "hooks/post-commit", "#!/bin/sh\necho ran > \""+forwardSlash(marker)+"\"\n")
	if err := os.Chmod(filepath.Join(hooks, "post-commit"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = "+forwardSlash(globalIgnore)+
		"\n\thooksPath = "+forwardSlash(hooks)+"\n")

	writeFile(t, repo, "global-cache.txt", "ignored globally\n")
	writeFile(t, repo, "normal-untracked.txt", "keep me\n")

	// Trap check: under this user config a commit runs the hook. This proves the hook is live,
	// so the capture's absence of the marker means something.
	testGit(t, repo, "commit", "--allow-empty", "-m", "trap")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("trap hook did not run under the user config: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "glob1"))
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if reason, ok := exclusionOf(pkg.Manifest, "global-cache.txt"); !ok || reason != ReasonGitignored {
		t.Fatalf("globally ignored file: exclusion = (%q, %v), want gitignored", reason, ok)
	}
	if !containsString(filePaths(pkg.Manifest), "normal-untracked.txt") {
		t.Fatalf("non-ignored untracked file was not captured: %v", filePaths(pkg.Manifest))
	}
	if want, err := fileSHA256(globalIgnore); err != nil || pkg.Manifest.GlobalExcludesSHA256 != want {
		t.Fatalf("manifest records excludes hash %q, want %q (err %v)", pkg.Manifest.GlobalExcludesSHA256, want, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("a hook ran during capture")
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// --- 5. Pre-publish boundary ---

func TestCaptureDetectsChangeBeforePublish(t *testing.T) {
	repo := simpleRepo(t)
	mtime := time.Date(2022, 3, 4, 5, 6, 7, 0, time.UTC)
	path := filepath.Join(repo, "keep.txt")
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	out := tmpDir(t)
	hooks := captureHooks{beforePublish: func() {
		if err := os.WriteFile(path, []byte("KEEP.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}}
	_, err := capture(context.Background(), captureReq(repo, out, "pub1"), hooks)
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureGuardMutationAfterSecondCallNotPublished(t *testing.T) {
	repo := simpleRepo(t)
	mtime := time.Date(2021, 2, 3, 4, 5, 6, 0, time.UTC)
	path := filepath.Join(repo, "keep.txt")
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	out := tmpDir(t)
	calls := 0
	req := captureReq(repo, out, "pub2")
	req.Guard = func(context.Context) error {
		calls++
		if calls == 2 {
			// Same size, mtime restored, and the guard still returns nil.
			if err := os.WriteFile(path, []byte("KEEP.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	_, err := Capture(context.Background(), req)
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	outputIsEmpty(t, out)
}

func TestCaptureRunsGuardThreeTimesOnSuccess(t *testing.T) {
	repo := simpleRepo(t)
	calls := 0
	req := captureReq(repo, tmpDir(t), "pub3")
	req.Guard = func(context.Context) error { calls++; return nil }
	if _, err := Capture(context.Background(), req); err != nil {
		t.Fatalf("capture: %v", err)
	}
	if calls != 3 {
		t.Fatalf("guard calls = %d, want 3", calls)
	}
}

// --- 6. Attribute and line-ending round trips ---

func TestCaptureNormalizesCRLFUnderTextEolRule(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, ".gitattributes", "*.txt text eol=lf\n")
	writeFile(t, repo, "doc.txt", "one\r\ntwo\r\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "crlf under text eol=lf")
	out := tmpDir(t)
	pkg, err := Capture(context.Background(), captureReq(repo, out, "crlf1"))
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Manifest.TreeSHA != testGit(t, repo, "rev-parse", "HEAD^{tree}") {
		t.Fatal("normalized tree differs from Git")
	}
	wt := restoreFresh(t, pkg)
	if got := readString(t, filepath.Join(wt, "doc.txt")); got != "one\ntwo\n" {
		t.Fatalf("restored content = %q", got)
	}
}

func TestCaptureAllowsLFUnderSameRuleAndRestoresClean(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, ".gitattributes", "*.txt text eol=lf\n")
	writeFile(t, repo, "doc.txt", "one\ntwo\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "lf under text eol=lf")
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "lf1"))
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	wt := restoreFresh(t, pkg)
	if got := readString(t, filepath.Join(wt, "doc.txt")); got != "one\ntwo\n" {
		t.Fatalf("restored doc.txt = %q", got)
	}
	if out := testGitEnv(t, wt, []string{"GIT_OPTIONAL_LOCKS=0"}, "status", "--porcelain=v1"); out != "" {
		t.Fatalf("restored worktree is not clean:\n%s", out)
	}
}

func TestCaptureRestoresCRLFWithoutAttributesExactlyAndClean(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, "crlf.txt", "one\r\ntwo\r\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "crlf plain")
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "crlf2"))
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	wt := restoreFresh(t, pkg)
	if got := readString(t, filepath.Join(wt, "crlf.txt")); got != "one\r\ntwo\r\n" {
		t.Fatalf("restored bytes = %q", got)
	}
	if out := testGitEnv(t, wt, []string{"GIT_OPTIONAL_LOCKS=0"}, "status", "--porcelain=v1"); out != "" {
		t.Fatalf("restored worktree is not clean:\n%s", out)
	}
}

func TestCaptureAllowsOrdinaryGitattributes(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, ".gitattributes", "* text=auto\n*.sh eol=lf\n*.md text eol=lf\n")
	writeFile(t, repo, "README.md", "# title\nbody\n")
	writeFile(t, repo, "run.sh", "echo run\n")
	writeFile(t, repo, "data.bin", "bin\x00\r\nary")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "ordinary attributes")
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "attr-ok"))
	if err != nil {
		t.Fatalf("ordinary attributes blocked the capture: %v", err)
	}
	for _, p := range []string{"README.md", "run.sh", "data.bin", ".gitattributes"} {
		fileByPath(t, pkg.Manifest, p)
	}
}

func TestCaptureNeverRunsCustomFilter(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, ".gitattributes", "*.dat filter=probe\n")
	writeFile(t, repo, "x.dat", "data\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "filter attr")
	marker := filepath.Join(tmpDir(t), "filter-ran.txt")
	testGit(t, repo, "config", "filter.probe.clean", "sh -c 'echo ran > \""+forwardSlash(marker)+"\"; cat'")
	testGit(t, repo, "config", "filter.probe.smudge", "sh -c 'echo ran > \""+forwardSlash(marker)+"\"; cat'")
	out := tmpDir(t)
	_, err := Capture(context.Background(), captureReq(repo, out, "filter1"))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("a custom filter was executed")
	}
	outputIsEmpty(t, out)
}

func TestCaptureNormalizesIdentKeyword(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, ".gitattributes", "*.go ident\n")
	writeFile(t, repo, "v.go", "// $Id: v.go 1 $\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "ident")
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "ident1"))
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Manifest.TreeSHA != testGit(t, repo, "rev-parse", "HEAD^{tree}") {
		t.Fatal("ident tree differs from Git")
	}
	wt := restoreFresh(t, pkg)
	if got := readString(t, filepath.Join(wt, "v.go")); got != "// $Id$\n" {
		t.Fatalf("restored ident = %q", got)
	}
}

func TestRestoreRejectsTargetFilterAttributeWithoutRunningIt(t *testing.T) {
	pkg, _ := captureSimple(t, "rfilter")
	marker := filepath.Join(tmpDir(t), "target-filter-ran.txt")
	wt, err := restoreWithTarget(t, pkg, func(target string) {
		writeFile(t, target, ".git/info/attributes", "*.txt filter=probe\n")
		testGit(t, target, "config", "filter.probe.clean", "sh -c 'echo ran > \""+forwardSlash(marker)+"\"; cat'")
	})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("target filter was executed")
	}
	if _, statErr := os.Stat(wt); statErr != nil {
		t.Fatalf("isolated worktree must be kept for inspection: %v", statErr)
	}
}

func TestRestoreRejectsCRLFUnderTargetEolRule(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, "crlf.txt", "one\r\ntwo\r\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "crlf")
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "tcrlf"))
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	wt, err := restoreWithTarget(t, pkg, func(target string) {
		writeFile(t, target, ".git/info/attributes", "*.txt text eol=lf\n")
	})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	if _, statErr := os.Stat(wt); statErr != nil {
		t.Fatalf("isolated worktree must be kept: %v", statErr)
	}
}

// TestRestoreAcceptsTargetAutocrlfWhenGitReportsClean checks the status gate under a
// target that sets core.autocrlf=true. Git reports the raw CRLF file as clean there, so
// Restore must succeed with bytes unchanged. The gate itself still fails when git reports
// dirty, which the isolated check in verifyRestoredClean covers.
func TestRestoreAcceptsTargetAutocrlfWhenGitReportsClean(t *testing.T) {
	repo := simpleRepo(t)
	writeFile(t, repo, "crlf.txt", "one\r\ntwo\r\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "crlf")
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "autocrlf"))
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	wt, err := restoreWithTarget(t, pkg, func(target string) {
		testGit(t, target, "config", "core.autocrlf", "true")
	})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := readString(t, filepath.Join(wt, "crlf.txt")); got != "one\r\ntwo\r\n" {
		t.Fatalf("restored bytes changed: %q", got)
	}
}
