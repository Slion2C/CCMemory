package livesync

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// A projection moves its cursor only after the publish receipt. A lost receipt
// keeps the envelope and its request, and the replay sends the same batch.
func TestProjectionCursorWaitsForPublishReceipt(t *testing.T) {
	ctx := context.Background()
	ps := ProjectionStore{Dir: t.TempDir()}
	recs := makeRecords(0, `{"u":"hello"}`)
	state, err := ps.LoadState(srcKey)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := projectionRequest(t, batch)
	if err := ps.SavePublish(srcKey, q); err != nil {
		t.Fatal(err)
	}
	path, err := ps.SavePending(batch)
	if err != nil {
		t.Fatal(err)
	}
	store := newFakeStore()
	pub := &recordingPublisher{failNext: 1}

	if _, err := SendProjection(ctx, store, okFence, pub.publish, ps, state, batch, path, q); !errors.Is(err, errLostPublishACK) {
		t.Fatalf("lost receipt must surface, got %v", err)
	}
	cur, err := ps.LoadState(srcKey)
	if err != nil || cur.Offset != 0 || cur.Records != 0 {
		t.Fatalf("cursor moved without a receipt: %+v %v", cur, err)
	}
	pending, _, ok, err := ps.LoadPending(srcKey)
	if err != nil || !ok {
		t.Fatalf("pending envelope must stay until its receipt: %v", err)
	}
	saved, ok, err := ps.LoadPublish(srcKey)
	if err != nil || !ok {
		t.Fatalf("publish request must stay until its receipt: %v", err)
	}

	next, err := SendProjection(ctx, store, okFence, pub.publish, ps, cur, pending, path, saved)
	if err != nil {
		t.Fatal(err)
	}
	if len(pub.requests) != 2 {
		t.Fatalf("publish calls = %d, want 2", len(pub.requests))
	}
	first, second := pub.requests[0], pub.requests[1]
	if first.Live.BatchID != second.Live.BatchID || !bytes.Equal(first.Live.Manifest, second.Live.Manifest) || first.RequestID != second.RequestID {
		t.Fatal("replay must resend the same batch ID, bytes and request")
	}
	if next.Offset != sizeOf(recs) || next.Records != 1 {
		t.Fatalf("cursor after receipt = %+v", next)
	}
	if _, ok, _ := ps.LoadPublish(srcKey); ok {
		t.Fatal("acknowledged publish request must be cleared")
	}
}

// A projection request that names another batch is refused before any upload.
func TestProjectionRefusesRequestForAnotherBatch(t *testing.T) {
	ps := ProjectionStore{Dir: t.TempDir()}
	recs := makeRecords(0, `{"u":"hello"}`)
	state := ProjectionState{SourceKey: srcKey}
	batch, err := PlanProjection(state, "h", sizeOf(recs), recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	path, err := ps.SavePending(batch)
	if err != nil {
		t.Fatal(err)
	}
	other := projectionRequest(t, batch)
	other.Live.BatchID = "some-other-batch"
	store := newFakeStore()
	pub := &recordingPublisher{}
	if _, err := SendProjection(context.Background(), store, okFence, pub.publish, ps, state, batch, path, other); !errors.Is(err, ErrPublishMismatch) {
		t.Fatalf("want ErrPublishMismatch, got %v", err)
	}
	if store.calls != 0 || len(pub.requests) != 0 {
		t.Fatalf("a mismatched request must stop before upload and publish: uploads=%d publishes=%d", store.calls, len(pub.requests))
	}
}

// A delta's cursor moves only after its receipt. A lost receipt keeps the task
// at manifest-uploaded, and CommitDelta refuses it until the replay succeeds.
func TestDeltaCursorWaitsForPublishReceipt(t *testing.T) {
	ctx := context.Background()
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 0)
	appendFile(t, path, "{\"b\":2}\n")
	dir := t.TempDir()
	ts := TaskStore{Dir: dir}
	ls := LedgerStore{Dir: t.TempDir()}
	_ = ls.Save(testKey, l)
	_, scope, m := planDelta(t, l, path)
	task, err := NewDeltaTask(dir, testKey, m, scope)
	if err != nil {
		t.Fatal(err)
	}
	task = attachPublish(t, task, false, "")
	if err := ts.Save(task); err != nil {
		t.Fatal(err)
	}
	task, err = ExecuteDelta(ctx, newFakeStore(), okFence, ts, task)
	if err != nil {
		t.Fatal(err)
	}

	pub := &recordingPublisher{failNext: 1}
	if _, err := PublishDelta(ctx, pub.publish, ts, task); !errors.Is(err, errLostPublishACK) {
		t.Fatalf("lost receipt must surface, got %v", err)
	}
	if _, err := CommitDelta(ts, ls, testKey, l, task, path); err == nil {
		t.Fatal("a delta without its receipt must not move the cursor")
	}
	loaded, err := ts.Load()
	if err != nil || len(loaded) != 1 || loaded[0].State != StateManifestUploaded {
		t.Fatalf("task after lost receipt = %+v err %v", loaded, err)
	}

	replayed, err := PublishDelta(ctx, pub.publish, ts, loaded[0])
	if err != nil || replayed.State != StatePublished {
		t.Fatalf("replay did not publish: %s %v", replayed.State, err)
	}
	if len(pub.requests) != 2 {
		t.Fatalf("publish calls = %d, want 2", len(pub.requests))
	}
	first, second := pub.requests[0], pub.requests[1]
	if first.Live.BatchID != second.Live.BatchID || !bytes.Equal(first.Live.Manifest, second.Live.Manifest) {
		t.Fatal("delta replay must resend the same batch ID and manifest bytes")
	}
	next, err := CommitDelta(ts, ls, testKey, l, replayed, path)
	if err != nil || next.Offset != m.ToOffset {
		t.Fatalf("cursor after receipt = %+v err %v", next, err)
	}
}

// The first delta after a new baseline is a rebase. Its commit records the
// checkpoint the Hub now holds, so later deltas are not rebases.
func TestRebaseDeltaRecordsLivePublishedBaseline(t *testing.T) {
	ctx := context.Background()
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 0)
	appendFile(t, path, "{\"b\":2}\n")
	dir := t.TempDir()
	ts := TaskStore{Dir: dir}
	ls := LedgerStore{Dir: t.TempDir()}
	_ = ls.Save(testKey, l)
	_, scope, m := planDelta(t, l, path)
	task, err := NewDeltaTask(dir, testKey, m, scope)
	if err != nil {
		t.Fatal(err)
	}
	task = attachPublish(t, task, true, "cp-1")
	if err := ts.Save(task); err != nil {
		t.Fatal(err)
	}
	task, err = ExecuteDelta(ctx, newFakeStore(), okFence, ts, task)
	if err != nil {
		t.Fatal(err)
	}
	task, err = PublishDelta(ctx, (&recordingPublisher{}).publish, ts, task)
	if err != nil {
		t.Fatal(err)
	}
	next, err := CommitDelta(ts, ls, testKey, l, task, path)
	if err != nil {
		t.Fatal(err)
	}
	if next.LivePublished != "cp-1" {
		t.Fatalf("LivePublished = %q, want cp-1", next.LivePublished)
	}
}
