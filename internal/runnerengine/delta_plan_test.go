package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

func deltaFitFixture(t *testing.T) (livesync.Ledger, livesync.DeltaDecision, []byte, lineage.State, lineage.Copy) {
	t.Helper()
	rt := lineage.Runtime{DeviceID: "dev-delta", ID: "rt-delta", Generation: 1}
	c := lineage.Copy{ID: "copy-delta", DeviceID: rt.DeviceID, NativeKey: "claude:delta", LineageID: "lin-delta"}
	s := lineage.State{ID: c.LineageID, HistoryHead: lineage.EmptyHead(), Lease: &lineage.Lease{
		Claim: lineage.Claim{LeaseID: "L-delta", Epoch: 1, Runtime: rt, CopyID: c.ID}, Mode: "observed", RunID: "run-delta",
	}}
	ledger := livesync.Ledger{
		SourceKey: s.ID,
		Baseline:  livesync.Baseline{ManifestSHA256: strings.Repeat("a", 64), Offset: 0, FileHeadHash: strings.Repeat("c", 64)},
		Offset:    0, PrefixSHA256: strings.Repeat("b", 64),
	}
	raw := []byte(`{"type":"user","text":"a complete native range"}` + "\n")
	return ledger, livesync.DeltaDecision{Kind: livesync.DecisionDelta, From: 0, To: int64(len(raw))}, raw, s, c
}

func preparedDependency(t *testing.T, n int) preparedDeltaDependency {
	t.Helper()
	data := []byte(strings.Repeat("d", 100+n))
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	ref := livesync.DependencyRef{Logical: "session/tool-results/" + string(rune('a'+n)) + ".json", RawSHA256: digest, SHA256: digest, Size: int64(len(data))}
	return preparedDeltaDependency{ref: ref, object: livesync.DependencyObject{Logical: ref.Logical, SHA256: ref.SHA256, Size: ref.Size}}
}

// A new delta must fit its complete publish request before any object upload or
// task persistence. Dependencies shrink to a prefix; the native range is never
// dropped and the remainder is scheduled as a later task.
func TestFitDeltaTaskShrinksDependencyPrefixBeforeAnyUpload(t *testing.T) {
	ledger, dec, raw, s, c := deltaFitFixture(t)
	deps := []preparedDeltaDependency{preparedDependency(t, 0), preparedDependency(t, 1), preparedDependency(t, 2)}
	live := &LiveSync{dir: t.TempDir(), budgetMax: 1 << 30}
	full, err := live.fitDeltaTask(ledger, dec, raw, deps, s, c, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(full.objects) != 3 || full.more {
		t.Fatalf("generous capacity must keep every dependency: %d more=%v", len(full.objects), full.more)
	}
	wire, err := json.Marshal(full.publish)
	if err != nil {
		t.Fatal(err)
	}
	live.budgetMax = int64(len(wire)) - 1
	fitted, err := live.fitDeltaTask(ledger, dec, raw, deps, s, c, false, "")
	if err != nil {
		t.Fatal(err)
	}
	fitWire, err := json.Marshal(fitted.publish)
	if err != nil {
		t.Fatal(err)
	}
	if len(fitted.objects) >= 3 || !fitted.more || int64(len(fitWire)) > live.budgetMax {
		t.Fatalf("publish must shrink to the capacity: deps=%d more=%v wire=%d budget=%d", len(fitted.objects), fitted.more, len(fitWire), live.budgetMax)
	}
	sum := sha256.Sum256(raw)
	if fitted.manifest.FromOffset != dec.From || fitted.manifest.ToOffset != dec.To || fitted.manifest.RawSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("fitting dependencies must not drop or alter the native range")
	}
	live.budgetMax = 1
	if _, err := live.fitDeltaTask(ledger, dec, raw, deps, s, c, false, ""); !errors.Is(err, livesync.ErrBudgetRequestTooLarge) {
		t.Fatalf("an envelope that cannot fit must fail closed before persistence: %v", err)
	}
}

// A dependency-only task whose single frozen object cannot fit is a fixed
// capacity limit, not an "empty delta" planning error.
func TestFitDeltaTaskReportsCapacityForOversizedSoleDependency(t *testing.T) {
	ledger, _, _, s, c := deltaFitFixture(t)
	dep := preparedDependency(t, 0)
	dep.ref.Logical = strings.Repeat("very/long/logical/path/", 100) + "tool.json"
	live := &LiveSync{dir: t.TempDir(), budgetMax: 512}
	decision := livesync.DeltaDecision{Kind: livesync.DecisionNone, From: ledger.Offset, To: ledger.Offset}
	_, err := live.fitDeltaTask(ledger, decision, nil, []preparedDeltaDependency{dep}, s, c, false, "")
	if !errors.Is(err, livesync.ErrBudgetRequestTooLarge) {
		t.Fatalf("a sole oversized dependency must be a capacity error: %v", err)
	}
}

type failingAfterStore struct {
	inner  livesync.ObjectStore
	calls  int
	failAt int
	kinds  []string
}

func (s *failingAfterStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	s.calls++
	if s.calls == s.failAt {
		return "", livesync.ErrObjectDigest
	}
	s.kinds = append(s.kinds, kind)
	return s.inner.PutFile(ctx, kind, path)
}

// A version-one task persists its exact request and dependency objects before
// the first dependency upload. Each acknowledged dependency is durable, so a
// restart never re-uploads or re-initialises it.
func TestDeltaDependencyProgressSurvivesRestartOnNewTask(t *testing.T) {
	ctx := context.Background()
	ledger, dec, raw, s, c := deltaFitFixture(t)
	dir := t.TempDir()
	ts := livesync.TaskStore{Dir: filepath.Join(dir, "deltas")}
	if err := os.MkdirAll(ts.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var refs []livesync.DependencyRef
	var objects []livesync.DependencyObject
	for i := 0; i < 2; i++ {
		dep := preparedDependency(t, i)
		data := []byte(strings.Repeat("d", 100+i))
		object, err := livesync.StageDeltaDependency(ctx, ts.Dir, dep.ref, data)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, dep.ref)
		objects = append(objects, object)
	}
	m, err := livesync.NewDeltaManifestWithUpdates(ledger, dec, raw, refs, fenceOf(s), s.ID, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, err := livesync.NewDeltaTask(ts.Dir, s.ID, m, raw)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(task.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	request := liveRequest(s, c, lineage.KindDelta, m.BatchID, manifest, false, "")
	task.LocalVersion = livesync.DeltaTaskVersion
	task.DependencyObjects = objects
	task.Publish = &request
	if err := ts.Save(task); err != nil {
		t.Fatal(err)
	}

	inner := newRecordingStore()
	store := &failingAfterStore{inner: inner, failAt: 2}
	fence := func(context.Context) error { return nil }
	if _, err := livesync.ExecuteDelta(ctx, store, fence, ts, task); err == nil {
		t.Fatal("the second dependency was supposed to fail")
	}
	pending, err := ts.Load()
	if err != nil || len(pending) != 1 {
		t.Fatalf("failed dependency must keep the task: %v %d", err, len(pending))
	}
	if !pending[0].DependencyObjects[0].Uploaded || pending[0].DependencyObjects[1].Uploaded {
		t.Fatalf("only the acknowledged dependency may be marked uploaded: %+v", pending[0].DependencyObjects)
	}
	if pending[0].State != livesync.StatePlanned {
		t.Fatalf("a dependency failure must not advance the task state: %s", pending[0].State)
	}

	// A restart replays the task. The acknowledged dependency is skipped; only
	// the second dependency plus scope and manifest are uploaded again.
	replay := newRecordingStore()
	if _, err := livesync.ExecuteDelta(ctx, replay, fence, ts, pending[0]); err != nil {
		t.Fatal(err)
	}
	if len(replay.objects) != 3 {
		t.Fatalf("replay must upload only dep2 + scope + manifest, got %d", len(replay.objects))
	}
	if replay.objects[0].kind != livesync.DependencyKind || replay.objects[1].kind != livesync.DeltaScopeKind || replay.objects[2].kind != livesync.DeltaKind {
		t.Fatalf("unexpected replay order: %+v", replay.objects)
	}
	if err := ts.Remove(pending[0]); err != nil {
		t.Fatal(err)
	}
}
