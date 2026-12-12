package checkpointengine

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// plainWorkspaces is a non-Git workspace: Capture must not try the Git path.
type plainWorkspaces struct{}

func (plainWorkspaces) Probe(context.Context, string, string) WorkspaceInfo {
	return WorkspaceInfo{}
}
func (plainWorkspaces) HasRepository(context.Context, string) bool { return false }
func (plainWorkspaces) HasRemote(context.Context, string) bool     { return false }
func (plainWorkspaces) Capture(context.Context, string, WorkspaceOptions) (WorkspaceCapture, error) {
	return WorkspaceCapture{}, os.ErrInvalid
}
func (plainWorkspaces) PushRemote(context.Context, string) (string, error) { return "", nil }
func (plainWorkspaces) RemoteURL(context.Context, string, string) string   { return "" }
func (plainWorkspaces) Pin(context.Context, string, string, string) error  { return nil }

type realBundles struct{}

func (realBundles) Capture(ctx context.Context, req codecheckpoint.CaptureRequest) (codecheckpoint.Package, error) {
	return codecheckpoint.Capture(ctx, req)
}

// A Hub session that runs in a plain directory must attach the standalone
// directory snapshot to its checkpoint, and the Hub restore entry must unpack
// it into an empty target without creating a Git repository.
func TestCaptureNonGitWorkspaceAttachesDirectorySnapshot(t *testing.T) {
	item := newRedactableCaptureClaude(t)
	if err := os.WriteFile(filepath.Join(item.CWD, "notes.txt"), []byte("hello from runner1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Options{
		DataDir:    t.TempDir(),
		State:      agentstate.New(claude.State{}),
		Source:     captureSource{items: []sessions.Session{item}},
		Adapters:   map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}},
		Workspaces: plainWorkspaces{},
		Bundles:    realBundles{},
	})
	receipt := runner.ProtocolReceipt{
		LineageID: "lin-dir",
		Copy:      lineageCopy("copy-dir", item, home),
		Claim:     lineageClaim("dev-dir"),
		Run:       lineageRun("run-dir"),
	}
	cp, err := engine.Capture(context.Background(), CaptureRequest{Receipt: receipt, Mode: "quiesced"})
	if err != nil {
		t.Fatal(err)
	}
	if cp.Workspace != nil {
		t.Fatalf("non-git workspace gained a Git binding: %+v", cp.Workspace)
	}
	if cp.Code == nil || cp.Code.Kind != codecheckpoint.KindDirectory {
		t.Fatalf("code binding = %+v", cp.Code)
	}
	manifest, err := os.ReadFile(engine.objectPath(cp.Code.ManifestSHA256))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(manifest), "notes.txt") {
		t.Fatalf("code manifest does not contain the workspace file:\n%s", manifest)
	}
	if _, err := os.Stat(filepath.Join(item.CWD, ".git")); !os.IsNotExist(err) {
		t.Fatalf("capture created .git: %v", err)
	}

	// Restore through the same entry the Runner uses for a foreign checkpoint.
	scratch := t.TempDir()
	download := func(_ context.Context, digest, path string) error {
		src, err := os.Open(engine.objectPath(digest))
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.Create(path)
		if err != nil {
			return err
		}
		if _, err = io.Copy(dst, src); err != nil {
			_ = dst.Close()
			return err
		}
		return dst.Close()
	}
	target := filepath.Join(t.TempDir(), "restored")
	restored := lineage.Checkpoint{ID: cp.ID, Code: cp.Code}
	if err := RestoreBound(context.Background(), download, scratch, restored, target); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(target, "notes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "hello from runner1\n" {
		t.Fatalf("restored notes.txt = %q", raw)
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); !os.IsNotExist(err) {
		t.Fatalf("restore created .git: %v", err)
	}
}

func runHiddenGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	hideRestoreCommand(cmd)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// localGitWorkspaces is a Git worktree with no remote: CaptureEvidence freezes
// its files as a standalone code bundle instead of a pushed workspace ref.
type localGitWorkspaces struct{ root string }

func (w localGitWorkspaces) Probe(context.Context, string, string) WorkspaceInfo {
	return WorkspaceInfo{IsGit: true, WorktreeRoot: w.root, RepoKey: "local:test"}
}
func (localGitWorkspaces) HasRepository(context.Context, string) bool { return true }
func (localGitWorkspaces) HasRemote(context.Context, string) bool     { return false }
func (localGitWorkspaces) Capture(context.Context, string, WorkspaceOptions) (WorkspaceCapture, error) {
	return WorkspaceCapture{}, os.ErrInvalid
}
func (localGitWorkspaces) PushRemote(context.Context, string) (string, error) { return "", nil }
func (localGitWorkspaces) RemoteURL(context.Context, string, string) string   { return "" }
func (localGitWorkspaces) Pin(context.Context, string, string, string) error  { return nil }

func TestGitSnapshotRestoresIntoPlainWorkspace(t *testing.T) {
	repo := t.TempDir()
	if out, err := runHiddenGit(repo, "init", "-q"); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.js"), []byte("console.log(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "-A"},
		{"-c", "user.name=test", "-c", "user.email=test@example.invalid",
			"commit", "-q", "-m", "init"},
	} {
		if out, err := runHiddenGit(repo, args...); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	item := newRedactableCaptureClaude(t)
	item.CWD = repo
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Options{
		DataDir:    t.TempDir(),
		State:      agentstate.New(claude.State{}),
		Source:     captureSource{items: []sessions.Session{item}},
		Adapters:   map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}},
		Workspaces: localGitWorkspaces{root: repo},
		Bundles:    realBundles{},
	})
	receipt := runner.ProtocolReceipt{
		LineageID: "lin-local-git",
		Copy:      lineageCopy("copy-local-git", item, home),
		Claim:     lineageClaim("dev-local-git"),
		Run:       lineageRun("run-local-git"),
	}
	cp, err := engine.Capture(context.Background(), CaptureRequest{Receipt: receipt, Mode: "quiesced"})
	if err != nil {
		t.Fatal(err)
	}
	if cp.Workspace != nil || cp.Code == nil || cp.Code.Kind != codecheckpoint.KindGit {
		t.Fatalf("checkpoint = workspace %+v code %+v", cp.Workspace, cp.Code)
	}
	scratch := t.TempDir()
	download := func(_ context.Context, digest, path string) error {
		src, err := os.Open(engine.objectPath(digest))
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.Create(path)
		if err != nil {
			return err
		}
		if _, err = io.Copy(dst, src); err != nil {
			_ = dst.Close()
			return err
		}
		return dst.Close()
	}
	target := filepath.Join(t.TempDir(), "plain-restore")
	restored := lineage.Checkpoint{ID: cp.ID, Code: cp.Code}
	if err := RestoreBound(context.Background(), download, scratch, restored, target); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(target, "app.js"))
	if err != nil || string(raw) != "console.log(1)\n" {
		t.Fatalf("restored app.js = %q %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); !os.IsNotExist(err) {
		t.Fatalf("plain restore created .git: %v", err)
	}
}
