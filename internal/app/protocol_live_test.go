package app

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// strictDecode mirrors how the Hub reads a manifest: unknown fields are an error.
// A Runner envelope that the Hub cannot decode must fail here, not in production.
func strictDecode(t *testing.T, raw []byte, out any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		t.Fatalf("hub mirror rejects runner bytes: %v\n%s", err, raw)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("trailing data after runner manifest: %v", err)
	}
}

func TestRunnerProjectionEnvelopeDecodesOnHubMirror(t *testing.T) {
	raw := []byte("{\"type\":\"user\",\"text\":\"hello\"}\n")
	batch, err := livesync.PlanProjectionChecked(livesync.ProjectionState{SourceKey: "native"}, "file-head", true, int64(len(raw)),
		[]livesync.SourceRecord{{Offset: 0, EndOffset: int64(len(raw)), Raw: raw, Messages: []sessions.SyncedMessage{{LineOffset: 0, LineEndOffset: int64(len(raw)), Role: "user", Kind: "text", Text: "hello"}}}},
		nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := batch.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var m lineage.LiveProjectionManifest
	strictDecode(t, body, &m)
	if m.Schema != lineage.LiveProjectionSchema || m.Mode != lineage.LiveProjectionMode || m.Canonical || m.Recoverable {
		t.Fatalf("fixed fields changed: %+v", m)
	}
	if len(m.Records) != 1 || m.End.Records != 1 || m.End.Offset != int64(len(raw)) || m.End.Head == "" {
		t.Fatalf("records or end cursor not carried: %+v", m)
	}
	if m.Fence != (lineage.LiveFence{}) {
		t.Fatalf("unplanned fence should be zero: %+v", m.Fence)
	}
	// The receipt body is the exact envelope bytes, so the digest is stable.
	if ref := lineage.NewLivePublish(lineage.KindProjection, batch.BatchID, body, batch.Rebase, "ckpt"); ref.Object.Size != int64(len(body)) {
		t.Fatalf("publish object size: %+v", ref.Object)
	}
}

func TestRunnerDeltaManifestDecodesOnHubMirror(t *testing.T) {
	raw := []byte("{\"type\":\"user\"}\n")
	fence := livesync.Fence{LeaseID: "lease-1", ClaimEpoch: 3, RuntimeGeneration: 2, HeadRecords: 4, HeadHash: "head"}
	m, err := livesync.NewDeltaManifestWithUpdates(livesync.Ledger{}, livesync.DeltaDecision{Kind: livesync.DecisionDelta, From: 0, To: int64(len(raw))},
		raw, []livesync.DependencyRef{{Logical: "settings.json", RawSHA256: "raw", SHA256: "sha", Size: 4}}, fence, "lineage-1", "copy-1")
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var mirror lineage.LiveDeltaManifest
	strictDecode(t, body, &mirror)
	if mirror.Schema != lineage.LiveDeltaSchema || mirror.Mode != lineage.LiveDeltaMode || mirror.Recoverable != lineage.LiveDeltaRecoverable {
		t.Fatalf("fixed fields changed: %+v", mirror)
	}
	if mirror.Fence != (lineage.LiveFence{LeaseID: "lease-1", ClaimEpoch: 3, RuntimeGeneration: 2, HeadRecords: 4, HeadHash: "head"}) {
		t.Fatalf("fence not carried: %+v", mirror.Fence)
	}
	if len(mirror.DependencyUpdates) != 1 || mirror.DependencyUpdates[0].Logical != "settings.json" {
		t.Fatalf("dependency closure not carried: %+v", mirror.DependencyUpdates)
	}
}
