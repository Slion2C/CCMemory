package livesync

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)

func baseline() Baseline {
	return Baseline{ManifestSHA256: "m1", FileHeadHash: "head", Offset: 100, HistoryBase: "hb", Dependencies: []string{"dep1"}}
}

func TestPlanDeltaDecisions(t *testing.T) {
	cases := []struct {
		name string
		base Baseline
		in   DeltaInput
		want string
	}{
		{"no baseline", Baseline{}, DeltaInput{FileHeadHash: "head", Size: 200}, DecisionBaseline},
		{"file rewritten", baseline(), DeltaInput{FileHeadHash: "other", Size: 200, HistoryBase: "hb"}, DecisionBaseline},
		{"file truncated", baseline(), DeltaInput{FileHeadHash: "head", Size: 50, HistoryBase: "hb"}, DecisionBaseline},
		{"codex history_base changed", baseline(), DeltaInput{FileHeadHash: "head", Size: 200, HistoryBase: "hb2"}, DecisionBaseline},
		{"dependency missing", baseline(), DeltaInput{FileHeadHash: "head", Size: 200, HistoryBase: "hb", MissingDependencies: []string{"dep1"}}, DecisionBaseline},
		{"nothing new", baseline(), DeltaInput{FileHeadHash: "head", Size: 100, HistoryBase: "hb"}, DecisionNone},
		{"growth is a delta", baseline(), DeltaInput{FileHeadHash: "head", Size: 180, HistoryBase: "hb"}, DecisionDelta},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := PlanDelta(c.base, c.in)
			if got.Kind != c.want {
				t.Fatalf("kind = %s (%s), want %s", got.Kind, got.Reason, c.want)
			}
			if got.Kind == DecisionDelta && (got.From != 100 || got.To != 180) {
				t.Fatalf("delta range = [%d,%d)", got.From, got.To)
			}
		})
	}
}

func writeJSONL(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadScopeCutsAtLastCompleteRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path, "{\"a\":1}\n{\"b\":2}\n{\"partial")
	data, to, err := ReadScope(path, 0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"a\":1}\n{\"b\":2}\n" || to != int64(len(data)) {
		t.Fatalf("scope = %q to %d", data, to)
	}
	// An incomplete tail must wait for its newline.
	none, to2, err := ReadScope(path, to, 1<<20)
	if err != nil || len(none) != 0 || to2 != to {
		t.Fatalf("incomplete tail must not be uploaded: %q %d %v", none, to2, err)
	}
}

func TestReadScopeRespectsByteLimitAndStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path, "aaaa\nbbbb\ncccc\n")
	data, to, err := ReadScope(path, 5, 6)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "bbbb\n" || to != 10 {
		t.Fatalf("limited scope = %q to %d", data, to)
	}
	if _, _, err := ReadScope(path, 999, 10); err == nil {
		t.Fatal("start beyond EOF must fail closed")
	}
}

func TestCheckFenceRejectsAuthorityChanges(t *testing.T) {
	planned := Fence{LeaseID: "L1", ClaimEpoch: 3, RuntimeGeneration: 7, HeadRecords: 10, HeadHash: "h10"}
	if err := CheckFence(planned, planned); err != nil {
		t.Fatalf("unchanged fence must pass: %v", err)
	}
	grown := planned
	grown.HeadRecords, grown.HeadHash = 12, "h12"
	if err := CheckFence(planned, grown); err != nil {
		t.Fatalf("forward head movement must pass: %v", err)
	}
	cases := map[string]Fence{
		"lease":   {LeaseID: "L2", ClaimEpoch: 3, RuntimeGeneration: 7, HeadRecords: 10, HeadHash: "h10"},
		"epoch":   {LeaseID: "L1", ClaimEpoch: 4, RuntimeGeneration: 7, HeadRecords: 10, HeadHash: "h10"},
		"runtime": {LeaseID: "L1", ClaimEpoch: 3, RuntimeGeneration: 8, HeadRecords: 10, HeadHash: "h10"},
	}
	for name, cur := range cases {
		if err := CheckFence(planned, cur); !errors.Is(err, ErrFenceChanged) {
			t.Fatalf("%s change: want ErrFenceChanged, got %v", name, err)
		}
	}
	back := planned
	back.HeadRecords = 9
	if err := CheckFence(planned, back); !errors.Is(err, ErrHeadRegressed) {
		t.Fatalf("head rollback: got %v", err)
	}
	fork := planned
	fork.HeadHash = "other"
	if err := CheckFence(planned, fork); !errors.Is(err, ErrHeadRegressed) {
		t.Fatalf("same-length divergence: got %v", err)
	}
}

func TestNewDeltaManifestIsNonCanonicalAndStable(t *testing.T) {
	scope := []byte("{\"tool\":\"exec\",\"exit_code\":0}\n")
	dec := DeltaDecision{Kind: DecisionDelta, From: 100, To: 100 + int64(len(scope))}
	f := Fence{LeaseID: "L1", ClaimEpoch: 1, RuntimeGeneration: 2, HeadRecords: 4, HeadHash: "h"}
	m, err := NewDeltaManifest(baseline(), dec, scope, f, t0)
	if err != nil {
		t.Fatal(err)
	}
	if m.Mode != DeltaMode || m.Recoverable != DeltaRecoverable || m.Canonical {
		t.Fatalf("delta must be partial-live and non-canonical: %+v", m)
	}
	if m.ScopeSize != int64(len(scope)) || m.ScopeSHA256 != sha256Hex(scope) {
		t.Fatal("scope digest does not cover the uploaded bytes")
	}
	again, _ := NewDeltaManifest(baseline(), dec, scope, f, t0.Add(time.Hour))
	if again.BatchID != m.BatchID {
		t.Fatal("replanning the same range must keep the batch ID")
	}
	f2 := f
	f2.ClaimEpoch = 2
	other, _ := NewDeltaManifest(baseline(), dec, scope, f2, t0)
	if other.BatchID == m.BatchID {
		t.Fatal("a new epoch must start a new batch")
	}
	if _, err := NewDeltaManifest(baseline(), dec, scope[:3], f, t0); err == nil {
		t.Fatal("scope length that disagrees with the decision must fail")
	}
}

// fakeStore is a CAS double. It keeps each digest once, as the Hub does, and
// can simulate an upload that is stored but whose ACK is lost.
type fakeStore struct {
	objects       map[string]string
	newUploads    int
	calls         int
	ackLost       []bool
	corruptDigest bool
}

func (f *fakeStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	f.calls++
	d, err := FileDigest(path)
	if err != nil {
		return "", err
	}
	if f.corruptDigest {
		d = "bogus"
	}
	if _, ok := f.objects[d]; !ok {
		f.objects[d] = kind
		f.newUploads++
	}
	if len(f.ackLost) > 0 {
		lost := f.ackLost[0]
		f.ackLost = f.ackLost[1:]
		if lost {
			return "", errors.New("连接中断，确认丢失")
		}
	}
	return d, nil
}

func okFence(context.Context) error { return nil }

func newPlannedTask(t *testing.T, dir string) DeltaTask {
	t.Helper()
	scope := []byte("{\"a\":1}\n{\"b\":2}\n")
	dec := DeltaDecision{Kind: DecisionDelta, From: 100, To: 100 + int64(len(scope))}
	m, err := NewDeltaManifest(baseline(), dec, scope, Fence{LeaseID: "L1", ClaimEpoch: 1, RuntimeGeneration: 2}, t0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := NewDeltaTask(dir, srcKey, m, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := (TaskStore{Dir: dir}).Save(task); err != nil {
		t.Fatal(err)
	}
	return task
}

func TestExecuteDeltaHappyPathRemovesTask(t *testing.T) {
	dir := t.TempDir()
	ts := TaskStore{Dir: dir}
	task := newPlannedTask(t, dir)
	store := &fakeStore{objects: map[string]string{}}
	done, err := ExecuteDelta(context.Background(), store, okFence, ts, task)
	if err != nil {
		t.Fatal(err)
	}
	if done.State != StateAcked || store.newUploads != 2 {
		t.Fatalf("state %s, uploads %d", done.State, store.newUploads)
	}
	if store.objects[task.Manifest.ScopeSHA256] != DeltaScopeKind || store.objects[task.ManifestSHA256] != DeltaKind {
		t.Fatalf("objects stored under wrong kinds: %v", store.objects)
	}
	pending, _ := ts.Load()
	if len(pending) != 0 {
		t.Fatal("acknowledged task must not remain pending")
	}
	if _, err := os.Stat(task.ScopePath); !os.IsNotExist(err) {
		t.Fatal("scope file of an acknowledged task must be removed")
	}
}

func TestExecuteDeltaLostAckReplaysSameObjects(t *testing.T) {
	dir := t.TempDir()
	ts := TaskStore{Dir: dir}
	task := newPlannedTask(t, dir)
	// The Hub stores the manifest, then the response is lost.
	store := &fakeStore{objects: map[string]string{}, ackLost: []bool{false, true}}
	_, err := ExecuteDelta(context.Background(), store, okFence, ts, task)
	if err == nil {
		t.Fatal("lost ACK must surface as an error")
	}
	// Restart: a new process reloads the persisted task and resumes.
	loaded, err := ts.Load()
	if err != nil || len(loaded) != 1 || loaded[0].State != StateScopeUploaded {
		t.Fatalf("task after lost ACK = %+v err %v", loaded, err)
	}
	done, err := ExecuteDelta(context.Background(), store, okFence, ts, loaded[0])
	if err != nil {
		t.Fatal(err)
	}
	if done.State != StateAcked {
		t.Fatalf("replay did not finish: %s", done.State)
	}
	// Replays hit the CAS dedupe: the scope was stored once, the manifest once.
	if store.newUploads != 2 {
		t.Fatalf("object stored %d times, want 2 unique objects", store.newUploads)
	}
}

func TestExecuteDeltaFenceBlocksUploadsBeforeAnyBytesLeave(t *testing.T) {
	dir := t.TempDir()
	task := newPlannedTask(t, dir)
	store := &fakeStore{objects: map[string]string{}}
	fenced := func(context.Context) error { return ErrFenceChanged }
	_, err := ExecuteDelta(context.Background(), store, fenced, TaskStore{Dir: dir}, task)
	if !errors.Is(err, ErrFenceChanged) || store.calls != 0 {
		t.Fatalf("fence failure must stop before upload: calls=%d err=%v", store.calls, err)
	}
}

func TestExecuteDeltaRejectsDigestMismatch(t *testing.T) {
	dir := t.TempDir()
	task := newPlannedTask(t, dir)
	store := &fakeStore{objects: map[string]string{}, corruptDigest: true}
	if _, err := ExecuteDelta(context.Background(), store, okFence, TaskStore{Dir: dir}, task); !errors.Is(err, ErrObjectDigest) {
		t.Fatalf("want ErrObjectDigest, got %v", err)
	}
}

func TestTaskStoreLoadFailsClosedOnCorruptRecord(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, "bad.json"), "{not json")
	if _, err := (TaskStore{Dir: dir}).Load(); err == nil {
		t.Fatal("a corrupt task record must not be silently skipped")
	}
}

func TestSendProjectionReplaysPendingEnvelopeByteForByte(t *testing.T) {
	dir := t.TempDir()
	ps := ProjectionStore{Dir: dir}
	recs := makeRecords(0, `{"u":"hello"}`, `{"a":"hi"}`)
	state, err := ps.LoadState(srcKey)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	path, err := ps.SavePending(batch)
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{objects: map[string]string{}, ackLost: []bool{true}}
	if _, err := SendProjection(context.Background(), store, okFence, ps, state, batch, path); err == nil {
		t.Fatal("lost ACK must surface")
	}
	// The retry reads the pending file, so the envelope bytes do not change.
	pending, gotPath, ok, err := ps.LoadPending(srcKey)
	if err != nil || !ok || gotPath != path || pending.BatchID != batch.BatchID {
		t.Fatalf("pending envelope lost: ok=%v err=%v", ok, err)
	}
	next, err := SendProjection(context.Background(), store, okFence, ps, state, pending, path)
	if err != nil {
		t.Fatal(err)
	}
	if next.Records != 2 || next.Offset != sizeOf(recs) {
		t.Fatalf("state after ACK = %+v", next)
	}
	if store.newUploads != 1 {
		t.Fatalf("envelope stored %d times", store.newUploads)
	}
	if _, _, ok, _ := ps.LoadPending(srcKey); ok {
		t.Fatal("acknowledged envelope must be cleared")
	}
}

func TestSendProjectionCrashAfterStateSaveDoesNotDoubleApply(t *testing.T) {
	dir := t.TempDir()
	ps := ProjectionStore{Dir: dir}
	recs := makeRecords(0, `{"a":1}`)
	state := ProjectionState{SourceKey: srcKey}
	batch, _ := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	path, _ := ps.SavePending(batch)
	// Simulate a crash after SaveState but before ClearPending.
	applied, _ := ApplyAck(state, batch)
	if err := ps.SaveState(applied); err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{objects: map[string]string{}}
	next, err := SendProjection(context.Background(), store, okFence, ps, applied, batch, path)
	if err != nil {
		t.Fatal(err)
	}
	if next != applied {
		t.Fatalf("second apply moved the cursor: %+v", next)
	}
}

func TestProjectionStoreRejectsStateFromOtherSource(t *testing.T) {
	dir := t.TempDir()
	ps := ProjectionStore{Dir: dir}
	if err := ps.SaveState(ProjectionState{SourceKey: "a"}); err != nil {
		t.Fatal(err)
	}
	// Move the file under the other source's name to simulate a mix-up.
	raw, _ := os.ReadFile(ps.stem("a") + ".state.json")
	if err := os.WriteFile(ps.stem("b")+".state.json", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.LoadState("b"); err == nil {
		t.Fatal("state for another source must be rejected")
	}
}

func TestReadScopeCopiesExactBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.jsonl")
	want := []byte("{\"x\":\"é\"}\n")
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, err := ReadScope(path, 0, 1024)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("scope = %q err %v", got, err)
	}
}
