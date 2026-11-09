package runnerengine

import (
	"agentrepo/internal/content"
	"agentrepo/internal/platform/safefs"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCaptureObjectStreamsAndPreservesExistingDigestObject(t *testing.T) {
	data := bytes.Repeat([]byte("native export bytes\n"), 150000)
	input := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	got, _, err := safefs.Freeze(context.Background(), dir, input, content.MaxObjectSize)
	if err != nil || got != want {
		t.Fatalf("streamed object: %s %v", got, err)
	}
	path := filepath.Join(dir, got)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err = safefs.Freeze(context.Background(), dir, input, content.MaxObjectSize)
	if err != nil || got != want {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
		t.Fatal("dedupe replaced an immutable private object")
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("temporary copy leaked: %d %v", len(files), err)
	}
}

func TestCaptureObjectRejectsCorruptExistingCASWithoutRepair(t *testing.T) {
	data := []byte("new frozen bytes")
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	input := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	target := filepath.Join(dir, digest)
	bad := bytes.Repeat([]byte("x"), len(data))
	if err := os.WriteFile(target, bad, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := safefs.Freeze(context.Background(), dir, input, content.MaxObjectSize); err == nil {
		t.Fatal("corrupt object silently repaired")
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, bad) {
		t.Fatal("corrupt CAS object was overwritten")
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatal("failed capture left a temporary object")
	}
}

func TestCaptureObjectSizeAdmissionRunsBeforeCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(path, []byte("123456"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "not-created")
	if _, _, err := safefs.Freeze(context.Background(), dir, path, 5); !errors.Is(err, safefs.ErrObjectTooLarge) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("oversized source created a staging directory")
	}
}

func TestCaptureObjectCancelledBeforeIOCreatesNoObject(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	if _, _, err := safefs.Freeze(ctx, dir, "does-not-exist", content.MaxObjectSize); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatal("cancelled capture created an object")
	}
}
