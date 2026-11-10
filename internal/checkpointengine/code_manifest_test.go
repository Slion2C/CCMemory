package checkpointengine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The manifest reader accepts a file at its limit, refuses one over it, and stops when the
// context is done.
func TestReadCodeManifestEnforcesLimitAndContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readCodeManifest(context.Background(), path, 10)
	if err != nil || string(got) != "0123456789" {
		t.Fatalf("a file at the limit must read whole: %q %v", got, err)
	}
	if _, err := readCodeManifest(context.Background(), path, 9); err == nil {
		t.Fatal("a file over the limit was read")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readCodeManifest(ctx, path, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled manifest read must report context.Canceled: %v", err)
	}
}
