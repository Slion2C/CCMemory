package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"agentrepo/internal/agents"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
)

func protocolCheckpointVerifier(dataDir string) lineage.CheckpointVerifier {
	return func(ctx context.Context, copy lineage.Copy, cp lineage.Checkpoint) error {
		// "live" is accepted because Export re-reads the entire closure after
		// upload and refuses a mixed snapshot. The mode records that no process
		// stop was proven; the package itself is still byte-consistent.
		if cp.CaptureMode != "live" && cp.CaptureMode != "quiesced" {
			return lineage.ErrUnsupported
		}
		read := func(digest string) ([]byte, error) {
			if !lineage.ValidHash(digest) {
				return nil, lineage.ErrConflict
			}
			raw, err := os.ReadFile(filepath.Join(contentfs.ObjectsDir(dataDir), digest[:2], digest))
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != digest {
				return nil, fmt.Errorf("checkpoint object checksum mismatch")
			}
			return raw, nil
		}
		raw, err := read(cp.Manifest)
		if err != nil {
			return err
		}
		engine := agents.StateEngine()
		manifest, err := engine.ReadManifest(raw)
		if err != nil {
			return err
		}
		if manifest.SessionKey != copy.NativeKey || !reflect.DeepEqual(manifest.Workspace, cp.Workspace) {
			return lineage.ErrConflict
		}
		adapter, ok := engine.For(manifest.Agent)
		if !ok {
			return lineage.ErrUnsupported
		}
		expected := map[string]bool{}
		for _, digest := range cp.Objects {
			expected[digest] = true
		}
		closure := map[string]bool{}
		for _, file := range manifest.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			closure[file.SHA256] = true
			if !expected[file.SHA256] {
				return lineage.ErrConflict
			}
			raw, err := read(file.SHA256)
			if err != nil {
				return err
			}
			if file.Kind != adapter.MainKind() {
				continue
			}
			for _, transcript := range agents.Transcripts() {
				if transcript.Name() != manifest.Agent {
					continue
				}
				scan, err := lineage.ReadTranscript(ctx, bytes.NewReader(raw), transcript)
				if err != nil {
					return err
				}
				if !scan.Complete || scan.Cut != cp.NativeCut || scan.Heads[len(scan.Heads)-1] != cp.CoversThrough {
					return lineage.ErrCheckpointLag
				}
			}
		}
		if len(expected) != len(closure) {
			return lineage.ErrConflict
		}
		return nil
	}
}
