package runnerengine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/runner/livesync"
)

// Exercise the filesystem-facing planner: a shorter replacement must reach the
// rebase planner instead of failing while reading at the old acknowledged offset.
func TestIndependentProjectionTruncationRebases(t *testing.T) {
	f := newPersistFixture(t, 12)
	live := f.liveFor(t)
	adapter := live.adapters[f.item.Agent]
	state := livesync.ProjectionState{SourceKey: f.hub.state.ID}
	first, err := live.planProjection(context.Background(), adapter, f.item, state, mustSize(t, f.file))
	if err != nil {
		t.Fatal(err)
	}
	state, err = livesync.ApplyAck(state, first)
	if err != nil {
		t.Fatal(err)
	}
	shorter := claudeLine(t, filepath.Join(f.item.Home, "work"), "user", "replacement") + "\n"
	if err := os.WriteFile(f.file, []byte(shorter), 0o600); err != nil {
		t.Fatal(err)
	}
	next, err := live.planProjection(context.Background(), adapter, f.item, state, int64(len(shorter)))
	if err != nil {
		t.Fatalf("truncation must produce a rebase, got %v", err)
	}
	if !next.Rebase || next.Generation != state.Generation+1 || next.Start.Offset != 0 || next.End.Offset != int64(len(shorter)) {
		t.Fatalf("incorrect replacement rebase: %+v", next)
	}
}

// Retries are real outgoing traffic too. A durable canonical batch must remain
// pending when the hourly capacity is lowered below its wire size, even if the
// liveHub already applied it. Restoring capacity must replay the same durable batch.
func TestIndependentCanonicalReplayHonorsBudget(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	f.hub.loseAck = true
	if err := live.flushCanonical(context.Background(), "tok", f.rt, f.hub.state, f.copy, f.item, 0); err == nil {
		t.Fatal("fixture must leave a durable lost-ACK request")
	}
	sends := len(f.hub.batchIDs)
	pendingBefore, err := os.ReadFile(live.canonicalTaskPath(f.hub.state.ID))
	if err != nil {
		t.Fatal(err)
	}
	live.budgetMax = 0
	state := f.hub.state
	err = live.replayCanonical(context.Background(), "tok", f.rt, &state)
	if !errors.Is(err, livesync.ErrBudgetRequestTooLarge) || len(f.hub.batchIDs) != sends {
		t.Fatalf("canonical replay bypassed exhausted budget: err=%v sends=%d -> %d", err, sends, len(f.hub.batchIDs))
	}
	if refused(err) {
		t.Fatal("capacity limits must not be treated as a liveHub refusal")
	}
	pendingAfter, err := os.ReadFile(live.canonicalTaskPath(state.ID))
	if err != nil || string(pendingBefore) != string(pendingAfter) {
		t.Fatalf("capacity denial discarded or rewrote the pending request: %v", err)
	}
	live.budgetMax = 1 << 30
	if err := live.replayCanonical(context.Background(), "tok", f.rt, &state); err != nil {
		t.Fatalf("restoring capacity must allow the saved request to replay: %v", err)
	}
	if len(f.hub.batchIDs) != sends+1 || f.hub.batchIDs[sends] != f.hub.batchIDs[0] {
		t.Fatalf("capacity recovery changed batch identity: %v", f.hub.batchIDs)
	}
	if _, err := os.Stat(live.canonicalTaskPath(state.ID)); !os.IsNotExist(err) {
		t.Fatalf("acknowledged replay task must be removed: %v", err)
	}
}

// liveHub validates dependency sizes against the uploaded CAS bytes, whose length
// changes when secrets are redacted. The manifest must describe those bytes.
func TestIndependentSanitizedDependencySizeMatchesObject(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	path := filepath.Join(t.TempDir(), "tool-result.json")
	raw := []byte(`{"text":"sk-` + strings.Repeat("a", 80) + `"}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, err := livesync.FileDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	store := newRecordingStore()
	refs, err := live.uploadDependencies(context.Background(), store, func(context.Context) error { return nil }, []depCandidate{{
		ref: livesync.DependencyRef{Logical: "tool-results/result.json", RawSHA256: sha, Size: int64(len(raw))}, path: path,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || len(store.objects) != 1 {
		t.Fatal("expected one dependency")
	}
	if refs[0].Size != int64(len(store.objects[0].data)) {
		t.Fatalf("manifest size %d != sanitized CAS size %d", refs[0].Size, len(store.objects[0].data))
	}
	if strings.Contains(string(store.objects[0].data), "sk-") {
		t.Fatal("secret left in dependency")
	}
}

// Raw-record limits alone do not bound the actual JSON + base64 HTTP body.
// Use a single large conversational message accepted by the production reader.
func TestIndependentProjectionWireEnvelopeFitsHTTP(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	raw := []byte(claudeLine(t, filepath.Join(f.item.Home, "work"), "assistant", strings.Repeat("a", 850<<10)) + "\n")
	if err := os.WriteFile(f.file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	batch, err := live.planProjection(context.Background(), live.adapters[f.item.Agent], f.item, livesync.ProjectionState{SourceKey: f.hub.state.ID}, int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := batch.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	// Base64 expands the manifest even before the outer protocol fields.
	if encoded := 4 * ((len(manifest) + 2) / 3); encoded >= 1<<20 {
		t.Fatalf("projection cannot pass HTTP 1 MiB limit: manifest=%d base64=%d", len(manifest), encoded)
	}
}
