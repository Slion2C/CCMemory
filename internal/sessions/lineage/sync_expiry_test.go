package lineage

import (
	"testing"
	"time"
)

// An unanswered on-demand sync used to be cleared at the deadline, so the UI
// silently reverted to "sync" and the import looked complete with no history.
// It must survive as a failed marker the operator can retry and read.
func TestExpiredSyncRequestStaysAsFailedMarker(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	created := now.Add(-3 * time.Minute)
	state := State{
		ID:           "hub-one",
		Runs:         map[string]Run{},
		Checkpoints:  map[string]Checkpoint{},
		IssuedClaims: map[string]Claim{},
		SyncRequest:  &SyncRequest{ID: "sync-1", DeviceID: "dev-a", CreatedAt: created},
	}
	tx := &memTx{store: newMemStore()}
	if err := Expire(tx, &state, now); err != nil {
		t.Fatal(err)
	}
	if state.SyncRequest == nil {
		t.Fatal("expired sync request was cleared")
	}
	if state.SyncRequest.Stage != "FAILED" || state.SyncRequest.Detail == "" {
		t.Fatalf("expired sync request = %+v, want FAILED with a detail", state.SyncRequest)
	}
	if !state.SyncRequest.CreatedAt.Equal(created) {
		t.Fatalf("expiry rewrote CreatedAt to %v, want %v", state.SyncRequest.CreatedAt, created)
	}
}

func TestLiveSyncRequestIsNotFailedByExpiry(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	state := State{
		ID:           "hub-one",
		Runs:         map[string]Run{},
		Checkpoints:  map[string]Checkpoint{},
		IssuedClaims: map[string]Claim{},
		SyncRequest:  &SyncRequest{ID: "sync-1", DeviceID: "dev-a", CreatedAt: now.Add(-30 * time.Second)},
	}
	tx := &memTx{store: newMemStore()}
	if err := Expire(tx, &state, now); err != nil {
		t.Fatal(err)
	}
	if state.SyncRequest == nil || state.SyncRequest.Stage != "" {
		t.Fatalf("live sync request = %+v, want it untouched", state.SyncRequest)
	}
}
