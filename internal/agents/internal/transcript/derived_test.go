package transcript_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"agentrepo/internal/agents/internal/transcript"
)

func makeDirLinkForTest(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if runtime.GOOS != "windows" {
		t.Skip("symlink unavailable on this system")
	}
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("directory link unavailable on this system: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
}

func TestWriteDerivedCreateNoopAppendAndRewrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "session.jsonl")

	// Create
	rewritten, err := transcript.WriteDerived(path, [][]byte{
		[]byte(`{"role":"user","text":"hello"}`),
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if !rewritten {
		t.Fatal("expected rewritten=true on initial creation")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"role\":\"user\",\"text\":\"hello\"}\n"
	if string(got) != want {
		t.Fatalf("content = %q, want %q", string(got), want)
	}
	initialInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// No-op
	rewritten, err = transcript.WriteDerived(path, [][]byte{
		[]byte(`{"role":"user","text":"hello"}`),
	})
	if err != nil {
		t.Fatalf("noop failed: %v", err)
	}
	if rewritten {
		t.Fatal("expected rewritten=false on no-op")
	}
	noopInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(initialInfo, noopInfo) {
		t.Fatal("no-op changed file identity")
	}

	// Append keeps os.SameFile
	rewritten, err = transcript.WriteDerived(path, [][]byte{
		[]byte(`{"role":"user","text":"hello"}`),
		[]byte(`{"role":"assistant","text":"world"}`),
	})
	if err != nil {
		t.Fatalf("append failed: %v", err)
	}
	if rewritten {
		t.Fatal("expected rewritten=false on append")
	}
	appendInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(initialInfo, appendInfo) {
		t.Fatal("append changed file identity")
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want = "{\"role\":\"user\",\"text\":\"hello\"}\n{\"role\":\"assistant\",\"text\":\"world\"}\n"
	if string(got) != want {
		t.Fatalf("after append = %q, want %q", string(got), want)
	}

	// Rewrite replaces identity
	rewritten, err = transcript.WriteDerived(path, [][]byte{
		[]byte(`{"role":"user","text":"rewound"}`),
	})
	if err != nil {
		t.Fatalf("rewrite failed: %v", err)
	}
	if !rewritten {
		t.Fatal("expected rewritten=true on rewrite")
	}
	rewriteInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(appendInfo, rewriteInfo) {
		t.Fatal("rewrite kept the old file identity")
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want = "{\"role\":\"user\",\"text\":\"rewound\"}\n"
	if string(got) != want {
		t.Fatalf("after rewrite = %q, want %q", string(got), want)
	}
}

func TestWriteDerivedRefusesSymlinkParentAndTarget(t *testing.T) {
	realDir := t.TempDir()
	parentLink := filepath.Join(t.TempDir(), "linked-parent")
	makeDirLinkForTest(t, realDir, parentLink)

	if _, err := transcript.WriteDerived(filepath.Join(parentLink, "s.jsonl"), [][]byte{[]byte(`{"a":1}`)}); err == nil {
		t.Fatal("expected error for symlinked parent directory")
	}

	target := filepath.Join(realDir, "real.jsonl")
	if err := os.WriteFile(target, []byte("existing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkFile := filepath.Join(realDir, "link.jsonl")
	if err := os.Symlink(target, linkFile); err != nil {
		t.Skipf("file symlink unavailable on this system: %v", err)
	}
	if _, err := transcript.WriteDerived(linkFile, [][]byte{[]byte(`{"a":1}`)}); err == nil {
		t.Fatal("expected error for symlinked target file")
	}
}
