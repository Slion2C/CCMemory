package livesync

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestProjectionUploadAckPersistsAcrossPublishYieldAndRestart(t *testing.T) {
	ps := ProjectionStore{Dir: t.TempDir()}
	records := makeRecords(0, `{"u":"hello"}`)
	state := ProjectionState{SourceKey: srcKey}
	batch, err := PlanProjection(state, "h", sizeOf(records), records, nil)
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
	if _, err := SendProjection(context.Background(), store, okFence, pub.publish, ps, state, batch, path, q); !errors.Is(err, errLostPublishACK) {
		t.Fatal(err)
	}
	if store.calls != 1 {
		t.Fatalf("uploads before pause %d", store.calls)
	}
	restarted := ProjectionStore{Dir: ps.Dir}
	if _, err := SendProjection(context.Background(), store, okFence, pub.publish, restarted, state, batch, path, q); err != nil {
		t.Fatal(err)
	}
	if store.calls != 1 {
		t.Fatalf("object reuploaded after durable ACK: %d", store.calls)
	}
	if _, err := os.Stat(ps.stem(srcKey) + ".upload-ack.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed upload ACK not cleaned: %v", err)
	}
}

func TestProjectionUploadAckCorruptionNeverPermitsPublish(t *testing.T) {
	ps := ProjectionStore{Dir: t.TempDir()}
	records := makeRecords(0, `{"u":"hello"}`)
	state := ProjectionState{SourceKey: srcKey}
	batch, err := PlanProjection(state, "h", sizeOf(records), records, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := projectionRequest(t, batch)
	path, err := ps.SavePending(batch)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ps.stem(srcKey)+".upload-ack.json", []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	store := newFakeStore()
	pub := &recordingPublisher{}
	if _, err := SendProjection(context.Background(), store, okFence, pub.publish, ps, state, batch, path, q); err == nil {
		t.Fatal("corrupt ACK accepted")
	}
	if store.calls != 0 || len(pub.requests) != 0 {
		t.Fatal("corrupt ACK triggered upload or publish")
	}
}
