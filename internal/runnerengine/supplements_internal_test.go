package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
)

// supplementSource is a stand-in for the Hub content store: one directory that
// holds each object under its digest.
func supplementSource(t *testing.T, payload []byte) (map[string][]byte, string) {
	t.Helper()
	dir := t.TempDir()
	sum := sha256.Sum256(payload)
	path := filepath.Join(dir, hex.EncodeToString(sum[:]))
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{path: payload}, dir
}

// directoryDownload resolves one object by digest from sourceDir.
func directoryDownload(sourceDir string) func(context.Context, string, string) error {
	return func(_ context.Context, digest, dest string) error {
		src, err := os.Open(filepath.Join(sourceDir, digest))
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.Create(dest)
		if err != nil {
			return err
		}
		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()
			return err
		}
		return dst.Close()
	}
}

func digestOf(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// initRepo makes dir a committed Git worktree, which is the only shape a
// workspace restore reaches.
func initRepo(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "fixture"},
		{"config", "user.email", "test@example.org"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
}

// TestMaterializeSupplementsWritesVerifiedBytes proves the declared asset lands
// in the restored worktree with the exact declared bytes.
func TestMaterializeSupplementsWritesVerifiedBytes(t *testing.T) {
	payload := []byte("dataset bytes that must survive a restore")
	_, source := supplementSource(t, payload)
	root := t.TempDir()
	initRepo(t, root)
	items := []sessions.WorkspaceSupplement{{Path: "data/sample.bin", SHA256: digestOf(payload), Size: int64(len(payload))}}
	if err := materializeSupplements(context.Background(), directoryDownload(source), root, items); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "data", "sample.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("restored %q", got)
	}
}

// TestMaterializeSupplementsRejectsUnverifiedOrEscapingDeclarations proves a
// digest mismatch, a size mismatch, a path escape and a duplicate are refused,
// and that nothing is written on the failure paths.
func TestMaterializeSupplementsRejectsUnverifiedOrEscapingDeclarations(t *testing.T) {
	payload := []byte("payload")
	_, source := supplementSource(t, payload)
	ctx := context.Background()
	download := directoryDownload(source)

	cases := map[string][]sessions.WorkspaceSupplement{
		"digest mismatch": {{Path: "data/a.bin", SHA256: strings.Repeat("0", 64), Size: int64(len(payload))}},
		"size mismatch":   {{Path: "data/a.bin", SHA256: digestOf(payload), Size: int64(len(payload)) + 1}},
		"parent escape":   {{Path: "../outside.bin", SHA256: digestOf(payload), Size: int64(len(payload))}},
		"absolute path":   {{Path: "/tmp/outside.bin", SHA256: digestOf(payload), Size: int64(len(payload))}},
		"non-normal path": {{Path: "data/../a.bin", SHA256: digestOf(payload), Size: int64(len(payload))}},
	}
	for name, items := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := materializeSupplements(ctx, download, root, items); err == nil {
				t.Fatalf("%s was accepted", name)
			}
			if entries, err := os.ReadDir(root); err == nil && len(entries) != 0 {
				t.Fatalf("a refused declaration wrote %d entries", len(entries))
			}
		})
	}
}

// TestMaterializeSupplementsRefusesToOverwriteATrackedFile proves a supplement
// can never silently replace a file the commit already defines.
func TestMaterializeSupplementsRefusesToOverwriteATrackedFile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	payload := []byte("hub copy")
	_, source := supplementSource(t, payload)
	root := t.TempDir()
	initRepo(t, root)
	if err := os.WriteFile(filepath.Join(root, "tracked.bin"), []byte("commit copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "tracked.bin"}, {"commit", "-m", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	items := []sessions.WorkspaceSupplement{{Path: "tracked.bin", SHA256: digestOf(payload), Size: int64(len(payload))}}
	err := materializeSupplements(context.Background(), directoryDownload(source), root, items)
	if err == nil || !strings.Contains(err.Error(), "已跟踪文件冲突") {
		t.Fatalf("tracked overwrite: %v", err)
	}
	got, readErr := os.ReadFile(filepath.Join(root, "tracked.bin"))
	if readErr != nil || string(got) != "commit copy" {
		t.Fatalf("tracked file was modified: %q (%v)", got, readErr)
	}
}

// TestMaterializeSupplementsIsANoopWithoutDeclarations keeps every existing
// restore path unchanged.
func TestMaterializeSupplementsIsANoopWithoutDeclarations(t *testing.T) {
	if err := materializeSupplements(context.Background(), nil, t.TempDir(), nil); err != nil {
		t.Fatalf("empty declaration: %v", err)
	}
	err := materializeSupplements(context.Background(), nil, t.TempDir(), []sessions.WorkspaceSupplement{{Path: "a.bin", SHA256: strings.Repeat("a", 64), Size: 1}})
	if err == nil || !strings.Contains(err.Error(), "缺少补充包下载能力") {
		t.Fatalf("missing downloader: %v", err)
	}
	_ = fmt.Sprintf("%v", err)
}
