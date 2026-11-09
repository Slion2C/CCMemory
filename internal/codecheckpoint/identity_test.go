package codecheckpoint

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCaptureSameTreeProducesSameSnapshotIdentity(t *testing.T) {
	repo := simpleRepo(t)
	first, err := Capture(context.Background(), CaptureRequest{
		SourceRoot: repo, OutputDir: tmpDir(t), CheckpointID: "cp-first",
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := Capture(context.Background(), CaptureRequest{
		SourceRoot: repo, OutputDir: tmpDir(t), CheckpointID: "cp-second", SessionKey: "session-b",
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Manifest.SnapshotSHA != second.Manifest.SnapshotSHA ||
		first.Manifest.TreeSHA != second.Manifest.TreeSHA ||
		first.Manifest.BundleSHA256 != second.Manifest.BundleSHA256 ||
		first.Manifest.RefName != second.Manifest.RefName ||
		first.Manifest.BundleFile != second.Manifest.BundleFile {
		t.Fatalf("same code produced different snapshot identity:\n%+v\n%+v", first.Manifest, second.Manifest)
	}
	if first.Manifest.CheckpointID != "" || first.Manifest.SessionKey != "" || first.Manifest.CreatedAt != "" {
		t.Fatalf("checkpoint identity leaked into the content manifest: %+v", first.Manifest)
	}
	if !reflect.DeepEqual(first.Manifest, second.Manifest) {
		t.Fatalf("manifests differ for the same tree:\n%+v\n%+v", first.Manifest, second.Manifest)
	}
	if filepath.Base(first.BundlePath) != first.Manifest.SnapshotSHA+".bundle" {
		t.Fatalf("bundle is not snapshot-addressed: %s", first.BundlePath)
	}
	firstBundle, err := os.ReadFile(first.BundlePath)
	if err != nil {
		t.Fatal(err)
	}
	secondBundle, err := os.ReadFile(second.BundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstBundle, secondBundle) {
		t.Fatal("same tree produced different bundle bytes")
	}
	firstManifest, err := os.ReadFile(first.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	secondManifest, err := os.ReadFile(second.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstManifest, secondManifest) {
		t.Fatal("same tree produced different manifest bytes")
	}
}
