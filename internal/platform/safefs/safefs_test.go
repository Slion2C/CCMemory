package safefs_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/platform/safefs"
)

func TestReadBoundedAdmitsRegularFilesAndRejectsLimits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	body := []byte(`{"format":"v1"}`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := safefs.ReadBounded(context.Background(), path, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("body = %q", got)
	}
	if _, err := safefs.ReadBounded(context.Background(), path, int64(len(body)-1)); !errors.Is(err, safefs.ErrObjectTooLarge) {
		t.Fatalf("limit error = %v", err)
	}
	if _, err := safefs.ReadBounded(context.Background(), dir, 1<<20); !errors.Is(err, safefs.ErrNotRegular) {
		t.Fatalf("directory error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := safefs.ReadBounded(ctx, path, 1<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
}

func TestFreezeIsContentAddressedAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(t.TempDir(), "rollout.jsonl")
	body := bytes.Repeat([]byte("record\n"), 1024)
	if err := os.WriteFile(source, body, 0o600); err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(dir, "objects")
	digest, size, err := safefs.Freeze(context.Background(), objects, source, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(body)) || digest != safefs.SHA256Hex(body) {
		t.Fatalf("freeze = %s %d", digest, size)
	}
	again, againSize, err := safefs.Freeze(context.Background(), objects, source, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if again != digest || againSize != size {
		t.Fatalf("second freeze = %s %d", again, againSize)
	}
	if _, _, err := safefs.Freeze(context.Background(), objects, source, int64(len(body)-1)); !errors.Is(err, safefs.ErrObjectTooLarge) {
		t.Fatalf("limit error = %v", err)
	}
	if _, _, err := safefs.Freeze(context.Background(), objects, dir, 1<<20); !errors.Is(err, safefs.ErrNotRegular) {
		t.Fatalf("directory freeze error = %v", err)
	}
}

func TestFreezeRejectsMismatchedExistingObject(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(t.TempDir(), "rollout.jsonl")
	body := []byte("same size object")
	if err := os.WriteFile(source, body, 0o600); err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(dir, "objects")
	digest, size, err := safefs.Freeze(context.Background(), objects, source, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(objects, digest), bytes.Repeat([]byte("x"), int(size)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := safefs.Freeze(context.Background(), objects, source, int64(len(body))); err == nil {
		t.Fatal("mismatched object was silently reused")
	}
}

func TestHashAndContextReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	body := []byte("payload")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, size, err := safefs.Hash(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if digest != safefs.SHA256Hex(body) || size != int64(len(body)) {
		t.Fatalf("hash = %s %d", digest, size)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := safefs.Hash(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel hash = %v", err)
	}
}

func TestWithinDistinguishesRootFromDescendants(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	child := filepath.Join(root, "attempt-1", "file")
	sibling := filepath.Join(filepath.Dir(root), "sibling")
	if !safefs.Within(root, child) {
		t.Fatal("child outside root")
	}
	if safefs.Within(root, root) {
		t.Fatal("strict containment accepted root")
	}
	if !safefs.WithinOrEqual(root, root) {
		t.Fatal("inclusive containment rejected root")
	}
	if safefs.Within(root, sibling) || safefs.WithinOrEqual(root, sibling) {
		t.Fatal("sibling accepted")
	}
}

func TestPlainAbsolutePathRejectsLinksAndAllowsMissingOnlyWhenAsked(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "regular")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := safefs.PlainAbsolutePath(regular, false)
	if err != nil || got != filepath.Clean(regular) {
		t.Fatalf("regular = %q %v", got, err)
	}
	missing := filepath.Join(dir, "new", "child")
	if _, err := safefs.PlainAbsolutePath(missing, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing without permission = %v", err)
	}
	if _, err := safefs.PlainAbsolutePath(missing, true); err != nil {
		t.Fatalf("missing with permission = %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(regular, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := safefs.PlainAbsolutePath(link, false); !errors.Is(err, safefs.ErrLinkedPath) {
		t.Fatalf("link error = %v", err)
	}
}
