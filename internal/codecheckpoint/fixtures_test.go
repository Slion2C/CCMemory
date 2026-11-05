package codecheckpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// tmpDir returns a fresh directory. Cleanup clears read-only bits first, since git on
// Windows can leave read-only object files behind.
func tmpDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { removeTree(dir) })
	return dir
}

// testGit runs a real git command for fixture setup and returns trimmed stdout.
func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := testGitRaw(dir, nil, args...)
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// testGitEnv runs git with extra environment entries, such as GIT_OPTIONAL_LOCKS=0 for
// reads that must not refresh the index.
func testGitEnv(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	out, err := testGitRaw(dir, env, args...)
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func testGitRaw(dir string, env []string, args ...string) ([]byte, error) {
	full := append([]string{
		"-c", "user.name=tester", "-c", "user.email=tester@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "core.autocrlf=false",
		"-c", "init.defaultBranch=main",
	}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	// Fixtures ignore the machine's system config, which can set core.autocrlf and would
	// change CRLF fixtures.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	cmd.Env = append(cmd.Env, env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.Bytes(), err
}

// newRepo creates an empty repository with no commits.
func newRepo(t *testing.T) string {
	t.Helper()
	dir := tmpDir(t)
	testGit(t, dir, "init", "-q")
	return dir
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sha256Of(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// repoState captures what a capture or restore must leave unchanged in a repository: HEAD,
// the real index bytes, and each working file's hash, size and modification time.
type repoState struct {
	head     string
	indexSum string
	files    map[string]string
}

func stateOf(t *testing.T, root string) repoState {
	t.Helper()
	st := repoState{files: map[string]string{}}
	st.head = testGitEnv(t, root, []string{"GIT_OPTIONAL_LOCKS=0"}, "rev-parse", "--verify", "-q", "HEAD")
	if data, err := os.ReadFile(filepath.Join(root, ".git", "index")); err == nil {
		sum := sha256.Sum256(data)
		st.indexSum = hex.EncodeToString(sum[:])
	}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		st.files[filepath.ToSlash(rel)] = sha256Of(string(data)) + " " + fi.ModTime().UTC().Format(time.RFC3339Nano)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func statusOf(t *testing.T, root string) string {
	t.Helper()
	return testGitEnv(t, root, []string{"GIT_OPTIONAL_LOCKS=0"}, "status", "--porcelain=v1", "-z", "--ignored")
}

func assertSameState(t *testing.T, what string, before, after repoState) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s changed:\nbefore=%+v\nafter=%+v", what, before, after)
	}
}

func filePaths(m Manifest) []string {
	out := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		out = append(out, f.Path)
	}
	sort.Strings(out)
	return out
}

func fileByPath(t *testing.T, m Manifest, p string) FileEntry {
	t.Helper()
	for _, f := range m.Files {
		if f.Path == p {
			return f
		}
	}
	t.Fatalf("manifest has no file %q; files=%v", p, filePaths(m))
	return FileEntry{}
}

func exclusionOf(m Manifest, p string) (string, bool) {
	for _, e := range m.Excluded {
		if e.Path == p {
			return e.Reason, true
		}
	}
	return "", false
}

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
