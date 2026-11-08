package runnerengine

import (
	"context"
	"errors"
	"fmt"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/httpapi"
)

// nativeAttachmentsV2Capability is the wire name of the native-state v2
// attachment closure. It deliberately aliases the HTTP constant instead of
// defining a second spelling: the Hub handler, the Runner and the baseline gate
// must agree on one string.
const nativeAttachmentsV2Capability = httpapi.CapabilityNativeAttachmentsV2

// requireNativeAttachmentsV2 checks the authenticated Hub snapshot before a v2
// package may cross the network. A v1 package keeps its historical behavior and
// needs no extra capability. A missing capability is the typed
// lineage.ErrUnsupported, so a caller can distinguish an old Hub from a storage
// or transport failure; it is never a reason to strip the attachment closure or
// to treat stored metadata as proof.
func requireNativeAttachmentsV2(ctx context.Context, source snapshotSource, token, format string) error {
	if format != agentstate.ManifestFormatV2 {
		return nil
	}
	if source == nil {
		return fmt.Errorf("%w：没有可用的 Hub 认证快照，无法确认 %s", lineage.ErrUnsupported, nativeAttachmentsV2Capability)
	}
	snap, err := source.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	for _, capability := range snap.Capabilities {
		if capability == nativeAttachmentsV2Capability {
			return nil
		}
	}
	// No source path, manifest digest or object list is echoed here: the value
	// may be logged by the Runner and must stay free of private locations.
	return fmt.Errorf("%w：Hub 未声明 %s", lineage.ErrUnsupported, nativeAttachmentsV2Capability)
}

// capabilitySnapshots returns the Hub read surface this worker already owns. It
// prefers the live worker's snapshot source and falls back to the protocol
// transport, never opening storage or a new HTTP client.
func (l *LiveSync) capabilitySnapshots() snapshotSource {
	if l.snapshots != nil {
		return l.snapshots
	}
	if l.protocol != nil && l.protocol.Transport != nil {
		return l.protocol.Transport
	}
	return nil
}

// baselineNeedsNativeAttachmentsV2 reports whether this frozen candidate is a
// v2 package. The decision comes from the exact bounded manifest read, never
// from task metadata, an object kind or a stored label.
func (l *LiveSync) baselineNeedsNativeAttachmentsV2(ctx context.Context, t *baselineTask) (bool, error) {
	manifest, err := l.readBaselineManifest(ctx, t.Checkpoint.Manifest)
	if err != nil {
		return false, err
	}
	return manifest.Format == agentstate.ManifestFormatV2, nil
}

// ensureBaselineNativeAttachmentsV2 keeps the immutable candidate exactly as
// frozen until a capable Hub is observed. It records the hold and sends nothing.
// A local read failure is held too; only a canceled context is returned without
// changing the task, so cancellation never manufactures a disposition.
func (l *LiveSync) ensureBaselineNativeAttachmentsV2(ctx context.Context, token string, t *baselineTask) error {
	needsV2, err := l.baselineNeedsNativeAttachmentsV2(ctx, t)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return l.holdBaseline(t, err)
	}
	if !needsV2 {
		return nil
	}
	if err := requireNativeAttachmentsV2(ctx, l.capabilitySnapshots(), token, agentstate.ManifestFormatV2); err != nil {
		if errors.Is(err, lineage.ErrUnsupported) {
			return l.holdBaseline(t, err)
		}
		return err
	}
	return nil
}
