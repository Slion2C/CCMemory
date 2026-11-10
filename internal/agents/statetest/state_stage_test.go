package statetest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentstate "agentrepo/internal/agentstate"
)

func TestStageFetchesAndVerifiesEveryFile(t *testing.T) {
	_, staged := exportToStaged(t, newClaudeFixture(t))
	if len(staged.Files) != 4 {
		t.Fatalf("staged files = %v", staged.Files)
	}
	for logical, path := range staged.Files {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s missing: %v", logical, err)
		}
	}
}

func TestStageRejectsDigestMismatchAndCleansUp(t *testing.T) {
	fixture := newClaudeFixture(t)
	cas := newFakeCAS(t)
	result := exportFixture(t, fixture, cas)

	target := result.Manifest.Files[0]
	object := filepath.Join(cas.dir, target.SHA256)
	if err := os.WriteFile(object, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, err := testStateEngine().Stage(context.Background(), result.Manifest, root, cas.fetch)
	if !errors.Is(err, agentstate.ErrDigestMismatch) {
		t.Fatalf("error = %v", err)
	}
	assertNoStageDirs(t, root)
}

func TestStageRejectsMissingObjectAndCleansUp(t *testing.T) {
	fixture := newClaudeFixture(t)
	cas := newFakeCAS(t)
	result := exportFixture(t, fixture, cas)
	if err := os.Remove(filepath.Join(cas.dir, result.Manifest.Files[0].SHA256)); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if _, err := testStateEngine().Stage(context.Background(), result.Manifest, root, cas.fetch); err == nil {
		t.Fatal("missing object must fail")
	}
	assertNoStageDirs(t, root)
}

func TestStageRejectsSymlinkedObject(t *testing.T) {
	fixture := newClaudeFixture(t)
	cas := newFakeCAS(t)
	result := exportFixture(t, fixture, cas)
	probeTarget := filepath.Join(t.TempDir(), "probe-target")
	if err := os.WriteFile(probeTarget, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(probeTarget, probeTarget+"-link"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	writeTestFile(t, outside, "outside")

	fetch := func(ctx context.Context, digest, dest string) error {
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		return os.Symlink(outside, dest)
	}
	root := t.TempDir()
	_, err := testStateEngine().Stage(context.Background(), result.Manifest, root, fetch)
	if !errors.Is(err, agentstate.ErrUnsafePath) {
		t.Fatalf("error = %v", err)
	}
	assertNoStageDirs(t, root)
}

func TestStageHonoursCancellation(t *testing.T) {
	fixture := newClaudeFixture(t)
	cas := newFakeCAS(t)
	result := exportFixture(t, fixture, cas)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	root := t.TempDir()
	if _, err := testStateEngine().Stage(ctx, result.Manifest, root, cas.fetch); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	assertNoStageDirs(t, root)
}

func TestStageRejectsInvalidManifest(t *testing.T) {
	root := t.TempDir()
	if _, err := testStateEngine().Stage(context.Background(), agentstate.Manifest{}, root, func(context.Context, string, string) error { return nil }); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("error = %v", err)
	}
	assertNoStageDirs(t, root)
}

func assertNoStageDirs(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "agentstate-stage-") {
			t.Fatalf("staging directory not cleaned up: %s", entry.Name())
		}
	}
}
