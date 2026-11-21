package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/content"
	"agentrepo/internal/live"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

const checkpointHistoryRawWindow int64 = 16 << 20
const maxLegacyTranscriptBytes int64 = 512 << 20

func stoppedCheckpointStream(cfg Options, source runner.WorkspaceSource, adapters map[string]sessions.TranscriptAdapter) runner.TranscriptStream {
	return func(ctx context.Context, r runner.ProtocolReceipt, from lineage.Head, consume func(lineage.Transcript) error) (lineage.TranscriptStats, error) {
		device := r.Run.Runtime.DeviceID
		if device == "" {
			device = r.Claim.Runtime.DeviceID
		}
		items, _, err := source.Snapshot(ctx, device)
		if err != nil {
			return lineage.TranscriptStats{}, err
		}
		for _, item := range items {
			home, err := filepath.EvalSymlinks(item.Home)
			if err != nil || item.Key != r.Copy.NativeKey || home != r.Copy.HomeID {
				continue
			}
			dir := filepath.Join(cfg.DataDir, "runner", "checkpoint-objects")
			digest, _, err := safefs.Freeze(ctx, dir, item.File, content.MaxObjectSize)
			if err != nil {
				return lineage.TranscriptStats{}, err
			}
			return streamCheckpointHistory(ctx, filepath.Join(dir, digest), digest, adapters[item.Agent], from, consume)
		}
		return lineage.TranscriptStats{}, errors.New("stopped native copy unavailable")
	}
}

func capturedCheckpointStream(cfg Options, adapters map[string]sessions.TranscriptAdapter) runner.TranscriptStream {
	return func(ctx context.Context, r runner.ProtocolReceipt, from lineage.Head, consume func(lineage.Transcript) error) (lineage.TranscriptStats, error) {
		if r.Checkpoint == nil || !lineage.ValidHash(r.Checkpoint.Manifest) {
			return lineage.TranscriptStats{}, lineage.ErrConflict
		}
		dir := filepath.Join(cfg.DataDir, "runner", "checkpoint-objects")
		raw, err := safefs.ReadBounded(ctx, filepath.Join(dir, r.Checkpoint.Manifest), maxCheckpointMetadataBytes)
		if err != nil {
			return lineage.TranscriptStats{}, err
		}
		if sha256Hex(raw) != r.Checkpoint.Manifest {
			return lineage.TranscriptStats{}, livesync.ErrObjectDigest
		}
		manifest, err := cfg.recoveryEngine().ReadManifest(raw)
		if err != nil {
			return lineage.TranscriptStats{}, err
		}
		if manifest.SessionKey != r.Copy.NativeKey {
			return lineage.TranscriptStats{}, lineage.ErrConflict
		}
		adapter, ok := cfg.recoveryEngine().For(manifest.Agent)
		if !ok {
			return lineage.TranscriptStats{}, lineage.ErrUnsupported
		}
		for _, file := range manifest.Files {
			if file.Kind != adapter.MainKind() {
				continue
			}
			if !lineage.ValidHash(file.SHA256) {
				return lineage.TranscriptStats{}, lineage.ErrConflict
			}
			if _, ok := adapters[manifest.Agent].(sessions.PackageTranscriptRenderer); ok && file.Kind == agentstate.KindOpaque {
				// An opaque package is one structured document. Render its
				// records the same way the adapter does, then stream that file;
				// the rendered bytes are the frozen record stream.
				objectPath := filepath.Join(dir, file.SHA256)
				payload, err := safefs.ReadBounded(ctx, objectPath, content.MaxObjectSize)
				if err != nil {
					return lineage.TranscriptStats{}, err
				}
				rendered, err := sessions.RenderPackageFile(filepath.Join(cfg.DataDir, "runner", "checkpoint-render"), adapters[manifest.Agent], payload)
				if err != nil {
					return lineage.TranscriptStats{}, err
				}
				defer os.Remove(rendered)
				raw, err := safefs.ReadBounded(ctx, rendered, content.MaxObjectSize)
				if err != nil {
					return lineage.TranscriptStats{}, err
				}
				return streamCheckpointHistory(ctx, rendered, sha256Hex(raw), adapters[manifest.Agent], from, consume)
			}
			return streamCheckpointHistory(ctx, filepath.Join(dir, file.SHA256), file.SHA256, adapters[manifest.Agent], from, consume)
		}
		return lineage.TranscriptStats{}, lineage.ErrCheckpointLag
	}
}

// streamCheckpointHistory is only for a private frozen object. It verifies the
// entire content address once before any consumer can send history, then walks
// bounded record windows on that same handle. It does not trust metadata as a
// digest and must never be used to skip a mutable live source's prefix proof.
func streamCheckpointHistory(ctx context.Context, path, digest string, adapter sessions.TranscriptAdapter, from lineage.Head, consume func(lineage.Transcript) error) (lineage.TranscriptStats, error) {
	if err := ctx.Err(); err != nil {
		return lineage.TranscriptStats{}, err
	}
	if !lineage.ValidHash(digest) || !from.Valid() || adapter == nil || consume == nil {
		return lineage.TranscriptStats{}, lineage.ErrConflict
	}
	atPath, err := os.Lstat(path)
	if err != nil {
		return lineage.TranscriptStats{}, err
	}
	if !atPath.Mode().IsRegular() {
		return lineage.TranscriptStats{}, errors.New("frozen native object is not regular")
	}
	f, err := os.Open(path)
	if err != nil {
		return lineage.TranscriptStats{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return lineage.TranscriptStats{}, err
	}
	if !os.SameFile(atPath, info) || !info.Mode().IsRegular() {
		return lineage.TranscriptStats{}, errSourceChanged
	}
	if info.Size() > content.MaxObjectSize {
		return lineage.TranscriptStats{}, errCheckpointObjectTooLarge
	}
	proofs, err := livesync.MultiPrefixDigest(ctx, f, []int64{info.Size()})
	if err != nil {
		return lineage.TranscriptStats{}, err
	}
	if proofs[info.Size()].SHA256 != digest {
		return lineage.TranscriptStats{}, livesync.ErrObjectDigest
	}
	if err := safefs.Unchanged(f, path, info); err != nil {
		return lineage.TranscriptStats{}, err
	}
	if info.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
			return lineage.TranscriptStats{}, err
		}
		if last[0] != '\n' {
			return lineage.TranscriptStats{}, fmt.Errorf("%w：记录流末尾没有换行", lineage.ErrCheckpointLag)
		}
	}
	anchor := lineage.EmptyAnchor()
	read := func(maxRecords int) (lineage.Transcript, error) {
		remaining := info.Size() - anchor.Cut.Offset
		if remaining < 0 {
			return lineage.Transcript{}, lineage.ErrCheckpointLag
		}
		section := io.NewSectionReader(f, anchor.Cut.Offset, min(remaining, checkpointHistoryRawWindow))
		window, _, err := lineage.ReadTranscriptWindow(ctx, section, adapter, anchor, maxRecords, 512<<10)
		if err != nil {
			return lineage.Transcript{}, err
		}
		if window.Cut.Offset == anchor.Cut.Offset && remaining > 0 {
			return lineage.Transcript{}, lineage.ErrCheckpointLag
		}
		// A raw section may end mid-record. Whole-source completeness was
		// checked separately; each retained record is still a complete line.
		window.Complete = true
		return window, nil
	}
	for anchor.Head.Records < from.Records {
		window, err := read(int(min(256, from.Records-anchor.Head.Records)))
		if err != nil {
			return lineage.TranscriptStats{}, err
		}
		if len(window.Lines) == 0 {
			return lineage.TranscriptStats{}, fmt.Errorf("%w：窗口没有记录", lineage.ErrCheckpointLag)
		}
		anchor = lineage.TranscriptAnchor{Head: window.Heads[len(window.Heads)-1], Cut: window.Cut}
	}
	if anchor.Head != from {
		return lineage.TranscriptStats{}, fmt.Errorf("%w：重放头 %+v 与期望头 %+v 不一致", lineage.ErrCheckpointLag, anchor.Head, from)
	}
	for anchor.Cut.Offset < info.Size() {
		window, err := read(256)
		if err != nil {
			return lineage.TranscriptStats{}, err
		}
		if err := safefs.Unchanged(f, path, info); err != nil {
			return lineage.TranscriptStats{}, err
		}
		if err := consume(window); err != nil {
			return lineage.TranscriptStats{}, err
		}
		anchor = lineage.TranscriptAnchor{Head: window.Heads[len(window.Heads)-1], Cut: window.Cut}
		if err := safefs.Unchanged(f, path, info); err != nil {
			return lineage.TranscriptStats{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return lineage.TranscriptStats{}, err
	}
	if err := safefs.Unchanged(f, path, info); err != nil {
		return lineage.TranscriptStats{}, err
	}
	return lineage.TranscriptStats{Head: anchor.Head, Cut: anchor.Cut, Complete: true}, nil
}
