package agentstate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFilesReadableOpensTheFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.jsonl")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !readableRegular(file) {
		t.Fatal("regular readable file must pass")
	}
	if readableRegular(dir) {
		t.Fatal("a directory is not a readable transcript file")
	}
	if readableRegular(filepath.Join(dir, "missing")) {
		t.Fatal("a missing file is not readable")
	}
}

func TestProbeHomeAliasCannotHideSourceHome(t *testing.T) {
	src := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(src, alias); err != nil {
		t.Skipf("symlinks unavailable here: %v", err)
	}
	if !sameOrInside(filepath.Join(alias, "projects"), src) {
		t.Fatal("a probe home inside a symlink to the source home must count as the source")
	}
}
