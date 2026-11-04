package livesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)

// fakeStore is a CAS double. It keeps each digest once, as the Hub does, and
// can simulate an upload that is stored but whose ACK is lost.
type fakeStore struct {
	objects       map[string]string
	newUploads    int
	uploadedBytes int64
	calls         int
	ackLost       []bool
	corruptDigest bool
}

func newFakeStore() *fakeStore { return &fakeStore{objects: map[string]string{}} }

func (f *fakeStore) PutFile(_ context.Context, kind, path string) (string, error) {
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
		info, _ := os.Stat(path)
		f.uploadedBytes += info.Size()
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

const testKey = "lineage-1"

// writeNative writes content to a fresh native file and returns its path.
func writeNative(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// ledgerAt returns the cursor of a baseline captured at offset.
func ledgerAt(t *testing.T, path string, offset int64) Ledger {
	t.Helper()
	sum, state, err := PrefixDigest(context.Background(), path, offset, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	return Ledger{
		SourceKey:    testKey,
		Baseline:     Baseline{ManifestSHA256: "m1", FileHeadHash: "head", Identity: "id1", Offset: offset},
		Offset:       offset,
		PrefixSHA256: sum,
		Hasher:       state,
	}
}

// input builds the DeltaInput a tick would see for path with the current prefix.
func input(t *testing.T, l Ledger, path string) DeltaInput {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	sum, _, err := PrefixDigest(context.Background(), path, l.Offset, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	return DeltaInput{FileHeadHash: "head", Identity: "id1", Size: info.Size(), PrefixSHA256: sum}
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

func fence(planned int64) Fence {
	return Fence{LeaseID: "L1", ClaimEpoch: 1, RuntimeGeneration: 2, HeadRecords: planned, HeadHash: "h"}
}

func TestPlanDeltaDecisions(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n{\"b\":2}\n")
	l := ledgerAt(t, path, 8)
	base := input(t, l, path)
	cases := []struct {
		name   string
		mutate func(DeltaInput) DeltaInput
		want   string
		reason string
	}{
		{"nothing new", func(in DeltaInput) DeltaInput { in.Size = l.Offset; return in }, DecisionNone, ""},
		{"growth", func(in DeltaInput) DeltaInput { in.Size = in.Size + 10; return in }, DecisionDelta, ""},
		{"file replaced", func(in DeltaInput) DeltaInput { in.Identity = "other"; return in }, DecisionBaseline, "file-replaced"},
		{"file rewritten head", func(in DeltaInput) DeltaInput { in.FileHeadHash = "x"; return in }, DecisionBaseline, "file-rewritten"},
		{"truncated", func(in DeltaInput) DeltaInput { in.Size = 3; return in }, DecisionBaseline, "file-truncated"},
		{"same-size middle rewrite", func(in DeltaInput) DeltaInput { in.PrefixSHA256 = "changed"; return in }, DecisionBaseline, "prefix-rewritten"},
		{"history_base changed", func(in DeltaInput) DeltaInput { in.HistoryBase = "hb2"; return in }, DecisionBaseline, "history-base-changed"},
		{"dependency missing", func(in DeltaInput) DeltaInput { in.MissingDependencies = []string{"dep"}; return in }, DecisionBaseline, "dependency-missing"},
		{"compressed stops", func(in DeltaInput) DeltaInput { in.Compressed = true; return in }, DecisionBlocked, "compressed-source-unsupported"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := PlanDelta(l, c.mutate(base))
			if got.Kind != c.want || (c.reason != "" && got.Reason != c.reason) {
				t.Fatalf("got %s/%s, want %s/%s", got.Kind, got.Reason, c.want, c.reason)
			}
		})
	}
	if got := PlanDelta(Ledger{}, base); got.Kind != DecisionBaseline {
		t.Fatalf("no baseline must start one, got %s", got.Kind)
	}
}

func TestPrefixDigestDetectsSameSizeMiddleRewrite(t *testing.T) {
	path := writeNative(t, "aaaa\nbbbb\ncccc\n")
	before, _, err := PrefixDigest(context.Background(), path, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("aaaa\nbXbb\ncccc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, _, err := PrefixDigest(context.Background(), path, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("a same-size change inside the acknowledged prefix must change the digest")
	}
}

func TestPrefixDigestLimitsAndCancellation(t *testing.T) {
	path := writeNative(t, "abcdef\n")
	if _, _, err := PrefixDigest(context.Background(), path, 7, 3); !errors.Is(err, ErrPrefixTooLarge) {
		t.Fatalf("over-limit verification must refuse, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := PrefixDigest(ctx, path, 7, 1<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled verification must stop, got %v", err)
	}
	if _, _, err := PrefixDigest(context.Background(), path, 999, 1<<20); !errors.Is(err, ErrPrefixShort) {
		t.Fatalf("a file shorter than the cursor must be reported, got %v", err)
	}
}

func TestReadScopeCutsAtLastCompleteRecord(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n{\"b\":2}\n{\"partial")
	data, to, err := ReadScope(context.Background(), path, 0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"a\":1}\n{\"b\":2}\n" || to != int64(len(data)) {
		t.Fatalf("scope = %q to %d", data, to)
	}
	none, to2, err := ReadScope(context.Background(), path, to, 1<<20)
	if err != nil || len(none) != 0 || to2 != to {
		t.Fatalf("incomplete tail must wait for its newline: %q %d %v", none, to2, err)
	}
	if _, _, err := ReadScope(context.Background(), path, 999, 10); err == nil {
		t.Fatal("start beyond EOF must fail closed")
	}
}

func TestReadScopeRespectsByteLimit(t *testing.T) {
	path := writeNative(t, "aaaa\nbbbb\ncccc\n")
	data, to, err := ReadScope(context.Background(), path, 5, 6)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "bbbb\n" || to != 10 {
		t.Fatalf("limited scope = %q to %d", data, to)
	}
}

func TestLooksCompressedRecognisesArchives(t *testing.T) {
	for _, head := range [][]byte{{0x1f, 0x8b, 8}, {0x28, 0xb5, 0x2f, 0xfd}, []byte("BZh9"), []byte("PK\x03\x04x")} {
		if !LooksCompressed(head) {
			t.Fatalf("%x must be compressed", head)
		}
	}
	if LooksCompressed([]byte(`{"type":"user"}`)) {
		t.Fatal("plain JSONL must not look compressed")
	}
}

func TestCheckFenceRejectsAuthorityChanges(t *testing.T) {
	planned := Fence{LeaseID: "L1", ClaimEpoch: 3, RuntimeGeneration: 7, HeadRecords: 10, HeadHash: "h10"}
	if err := CheckFence(planned, planned); err != nil {
		t.Fatalf("unchanged fence must pass: %v", err)
	}
	forward := planned
	forward.HeadRecords, forward.HeadHash = 12, "h12"
	if err := CheckFence(planned, forward); err != nil {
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
}

// planDelta runs one delta round over path and returns the scope bytes and the
// planned manifest for the current ledger.
func planDelta(t *testing.T, l Ledger, path string) (DeltaDecision, []byte, DeltaManifest) {
	t.Helper()
	dec := PlanDelta(l, input(t, l, path))
	if dec.Kind != DecisionDelta {
		t.Fatalf("expected a delta, got %s/%s", dec.Kind, dec.Reason)
	}
	scope, to, err := ReadScope(context.Background(), path, dec.From, MaxScopeBytes)
	if err != nil {
		t.Fatal(err)
	}
	dec.To = to
	m, err := NewDeltaManifest(l, dec, scope, fence(1), "lineage-1", "copy-1")
	if err != nil {
		t.Fatal(err)
	}
	return dec, scope, m
}

func TestCursorAdvancesAcrossRoundsAndUploadsOnlyNewBytes(t *testing.T) {
	path := writeNative(t, "{\"r\":0}\n")
	l := ledgerAt(t, path, 8)
	ts := TaskStore{Dir: t.TempDir()}
	ls := LedgerStore{Dir: t.TempDir()}
	if err := ls.Save(testKey, l); err != nil {
		t.Fatal(err)
	}
	store := newFakeStore()
	var sizes []int64
	for round := 1; round <= 3; round++ {
		appended := "{\"round\":" + string(rune('0'+round)) + ",\"tool\":\"exec\",\"exit_code\":0}\n"
		appendFile(t, path, appended)
		cur, ok, err := ls.Load(testKey)
		if err != nil || !ok {
			t.Fatal(err)
		}
		_, scope, m := planDelta(t, cur, path)
		if string(scope) != appended {
			t.Fatalf("round %d scope = %q, want only the new record", round, scope)
		}
		task, err := NewDeltaTask(ts.Dir, testKey, m, scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := ts.Save(task); err != nil {
			t.Fatal(err)
		}
		before := store.uploadedBytes
		task, err = ExecuteDelta(context.Background(), store, okFence, ts, task)
		if err != nil {
			t.Fatal(err)
		}
		task = publishDelta(t, ts, task)
		if _, err := CommitDelta(ts, ls, testKey, cur, task, path); err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, store.uploadedBytes-before)
	}
	for i, n := range sizes {
		// The bound covers the scope plus the fixed manifest overhead (a few hundred bytes of JSON).
		if n > int64(len(`{"round":1,"tool":"exec","exit_code":0}`))+1+1500 {
			t.Fatalf("round %d uploaded %d bytes; the whole transcript must not be resent", i+1, n)
		}
	}
	final, _, _ := ls.Load(testKey)
	info, _ := os.Stat(path)
	if final.Offset != info.Size() {
		t.Fatalf("cursor %d != file size %d", final.Offset, info.Size())
	}
	pending, _ := ts.Load()
	if len(pending) != 0 {
		t.Fatal("committed tasks must be removed")
	}
}

func TestManifestBytesAreStableAcrossReplans(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 0)
	appendFile(t, path, "{\"b\":2}\n")
	_, scope, first := planDelta(t, l, path)
	second, err := NewDeltaManifest(l, DeltaDecision{Kind: DecisionDelta, From: 0, To: first.ToOffset}, scope, fence(1), "lineage-1", "copy-1")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(second)
	if !bytes.Equal(a, b) || first.BatchID != second.BatchID {
		t.Fatal("replanning the same range and authority must give identical manifest bytes")
	}
}

func TestBatchIDBindsAuthorityAndContent(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 8)
	appendFile(t, path, "{\"b\":2}\n")
	dec := DeltaDecision{Kind: DecisionDelta, From: 8, To: 16}
	scope := []byte("{\"b\":2}\n")
	base, _ := NewDeltaManifest(l, dec, scope, fence(1), "lineage-1", "copy-1")
	variants := map[string]func() (DeltaManifest, error){
		"lineage": func() (DeltaManifest, error) { return NewDeltaManifest(l, dec, scope, fence(1), "lineage-2", "copy-1") },
		"copy":    func() (DeltaManifest, error) { return NewDeltaManifest(l, dec, scope, fence(1), "lineage-1", "copy-2") },
		"epoch": func() (DeltaManifest, error) {
			f := fence(1)
			f.ClaimEpoch = 2
			return NewDeltaManifest(l, dec, scope, f, "lineage-1", "copy-1")
		},
		"expected head": func() (DeltaManifest, error) {
			f := fence(1)
			f.HeadHash = "other"
			return NewDeltaManifest(l, dec, scope, f, "lineage-1", "copy-1")
		},
		"content": func() (DeltaManifest, error) {
			return NewDeltaManifest(l, dec, []byte("{\"b\":3}\n"), fence(1), "lineage-1", "copy-1")
		},
	}
	for name, make := range variants {
		m, err := make()
		if err != nil {
			t.Fatal(err)
		}
		if m.BatchID == base.BatchID {
			t.Fatalf("changing %s must change the batch ID", name)
		}
	}
}

func TestCommitIsIdempotentAndRefusesMismatch(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 0)
	appendFile(t, path, "{\"b\":2}\n")
	ts := TaskStore{Dir: t.TempDir()}
	ls := LedgerStore{Dir: t.TempDir()}
	_, scope, m := planDelta(t, l, path)
	task, _ := NewDeltaTask(ts.Dir, testKey, m, scope)
	_ = ts.Save(task)
	task, err := ExecuteDelta(context.Background(), newFakeStore(), okFence, ts, task)
	if err != nil {
		t.Fatal(err)
	}
	task = publishDelta(t, ts, task)
	once, err := CommitDelta(ts, ls, testKey, l, task, path)
	if err != nil {
		t.Fatal(err)
	}
	// A crash after the ledger save but before task removal replays the commit.
	again, err := CommitDelta(ts, ls, testKey, once, task, path)
	if err != nil || again.Offset != once.Offset {
		t.Fatalf("replayed commit must not move the cursor twice: %+v %v", again, err)
	}
	stale := l
	stale.Offset = 3
	if _, err := CommitDelta(ts, ls, testKey, stale, task, path); !errors.Is(err, ErrLedgerMismatch) {
		t.Fatalf("a commit from the wrong cursor must be refused, got %v", err)
	}
}

func TestExecuteDeltaLostAckReplaysSameObjects(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 0)
	appendFile(t, path, "{\"b\":2}\n")
	dir := t.TempDir()
	ts := TaskStore{Dir: dir}
	_, scope, m := planDelta(t, l, path)
	task, _ := NewDeltaTask(dir, testKey, m, scope)
	_ = ts.Save(task)
	store := newFakeStore()
	store.ackLost = []bool{false, true}
	if _, err := ExecuteDelta(context.Background(), store, okFence, ts, task); err == nil {
		t.Fatal("lost ACK must surface as an error")
	}
	loaded, err := ts.Load()
	if err != nil || len(loaded) != 1 || loaded[0].State != StateScopeUploaded {
		t.Fatalf("task after lost ACK = %+v err %v", loaded, err)
	}
	done, err := ExecuteDelta(context.Background(), store, okFence, ts, loaded[0])
	if err != nil || done.State != StateManifestUploaded {
		t.Fatalf("replay did not finish: %s %v", done.State, err)
	}
	if store.newUploads != 2 {
		t.Fatalf("stored %d unique objects, want 2", store.newUploads)
	}
}

func TestExecuteDeltaFenceBlocksUploads(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 0)
	appendFile(t, path, "{\"b\":2}\n")
	dir := t.TempDir()
	_, scope, m := planDelta(t, l, path)
	task, _ := NewDeltaTask(dir, testKey, m, scope)
	store := newFakeStore()
	fenced := func(context.Context) error { return ErrFenceChanged }
	if _, err := ExecuteDelta(context.Background(), store, fenced, TaskStore{Dir: dir}, task); !errors.Is(err, ErrFenceChanged) || store.calls != 0 {
		t.Fatalf("fence failure must stop before upload: calls=%d err=%v", store.calls, err)
	}
}

func TestExecuteDeltaRejectsDigestMismatch(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 0)
	appendFile(t, path, "{\"b\":2}\n")
	dir := t.TempDir()
	_, scope, m := planDelta(t, l, path)
	task, _ := NewDeltaTask(dir, testKey, m, scope)
	store := newFakeStore()
	store.corruptDigest = true
	if _, err := ExecuteDelta(context.Background(), store, okFence, TaskStore{Dir: dir}, task); !errors.Is(err, ErrObjectDigest) {
		t.Fatalf("want ErrObjectDigest, got %v", err)
	}
}

func TestTaskStoreLoadFailsClosedOnCorruptRecord(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (TaskStore{Dir: dir}).Load(); err == nil {
		t.Fatal("a corrupt task record must not be silently skipped")
	}
}

func TestBudgetPersistsAcrossRestartAndWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	now := t0
	ok, err := (BudgetStore{Path: path}).Reserve(now, 60, 100, time.Hour)
	if err != nil || !ok {
		t.Fatalf("first charge: %v %v", ok, err)
	}
	// A new BudgetStore value stands in for a restarted process.
	ok, err = (BudgetStore{Path: path}).Reserve(now.Add(time.Minute), 50, 100, time.Hour)
	if err != nil || ok {
		t.Fatalf("restart must not reset the hourly budget: %v %v", ok, err)
	}
	ok, _ = (BudgetStore{Path: path}).Reserve(now.Add(time.Minute), 40, 100, time.Hour)
	if !ok {
		t.Fatal("remaining budget must still be usable after restart")
	}
	ok, _ = (BudgetStore{Path: path}).Reserve(now.Add(time.Hour), 100, 100, time.Hour)
	if !ok {
		t.Fatal("a new window must reset the budget")
	}
}

func TestDebounceQuietAndMaxWait(t *testing.T) {
	d := NewDebounce(0)
	if d.Quiet != DefaultDeltaInterval {
		t.Fatalf("default quiet = %s", d.Quiet)
	}
	if d.Due(t0, time.Time{}, time.Time{}) {
		t.Fatal("a clean source must not be due")
	}
	if d.Due(t0.Add(30*time.Second), t0, t0) {
		t.Fatal("a source changed 30s ago must still be debounced")
	}
	if !d.Due(t0.Add(60*time.Second), t0, t0) {
		t.Fatal("a source quiet for the interval must be due")
	}
	// Writes never stop. The first unsent change is old, so the source is due.
	now := t0.Add(5 * time.Minute)
	if !d.Due(now, now.Add(-time.Second), t0) {
		t.Fatal("a source that never settles must still upload after MaxWait")
	}
	if d.Due(now, now.Add(-time.Second), now.Add(-time.Minute)) {
		t.Fatal("before MaxWait a busy source keeps waiting")
	}
}

func TestProjectionReplaysPendingEnvelopeByteForByte(t *testing.T) {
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
	store := newFakeStore()
	store.ackLost = []bool{true}
	pub := &recordingPublisher{}
	if _, err := SendProjection(context.Background(), store, okFence, pub.publish, ps, state, batch, path, projectionRequest(t, batch)); err == nil {
		t.Fatal("lost ACK must surface")
	}
	pending, gotPath, ok, err := ps.LoadPending(srcKey)
	if err != nil || !ok || gotPath != path || pending.BatchID != batch.BatchID {
		t.Fatalf("pending envelope lost: ok=%v err=%v", ok, err)
	}
	next, err := SendProjection(context.Background(), store, okFence, pub.publish, ps, state, pending, path, projectionRequest(t, pending))
	if err != nil {
		t.Fatal(err)
	}
	if next.Records != 2 || next.Offset != sizeOf(recs) || store.newUploads != 1 {
		t.Fatalf("state %+v uploads %d", next, store.newUploads)
	}
	if _, _, ok, _ := ps.LoadPending(srcKey); ok {
		t.Fatal("acknowledged envelope must be cleared")
	}
}

func TestProjectionCrashAfterStateSaveDoesNotDoubleApply(t *testing.T) {
	dir := t.TempDir()
	ps := ProjectionStore{Dir: dir}
	recs := makeRecords(0, `{"a":1}`)
	state := ProjectionState{SourceKey: srcKey}
	batch, _ := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	path, _ := ps.SavePending(batch)
	applied, _ := ApplyAck(state, batch)
	if err := ps.SaveState(applied); err != nil {
		t.Fatal(err)
	}
	pub := &recordingPublisher{}
	next, err := SendProjection(context.Background(), newFakeStore(), okFence, pub.publish, ps, applied, batch, path, projectionRequest(t, batch))
	if err != nil || next != applied {
		t.Fatalf("second apply moved the cursor: %+v %v", next, err)
	}
}

func TestProjectionStoreRejectsStateFromOtherSource(t *testing.T) {
	ps := ProjectionStore{Dir: t.TempDir()}
	if err := ps.SaveState(ProjectionState{SourceKey: "a"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(ps.stem("a") + ".state.json")
	if err := os.WriteFile(ps.stem("b")+".state.json", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.LoadState("b"); err == nil {
		t.Fatal("state for another source must be rejected")
	}
}
