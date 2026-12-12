package lineage

import (
	"context"
	"errors"
	"testing"
)

func consentStore(managed bool) (*Service, *memStore) {
	rt := Runtime{DeviceID: "dev-a", ID: "rt-a", Generation: 1}
	store := newMemStore(rt)
	store.states["lin-a"] = State{
		ID: "lin-a", RepoKey: "git:example/repo",
		Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{},
		DeviceWorkspaces: map[string]string{"dev-a": "D:/work/demo"},
		HistoryHead:      EmptyHead(),
	}
	store.copies["copy-a"] = Copy{ID: "copy-a", DeviceID: "dev-a", LineageID: "lin-a", NativeKey: "native"}
	store.workspaces = map[string]ProjectWorkspace{
		"ws-dir": {ID: "ws-dir", DeviceID: "dev-a", Path: "D:/work/demo", Kind: "directory", Managed: managed},
	}
	return New(store, Options{}), store
}

func TestCheckpointRequiresConsentForUserDirectory(t *testing.T) {
	svc, _ := consentStore(false)
	admin := Caller{Principal: "admin", Admin: true}
	if _, err := svc.RequestCheckpoint(context.Background(), admin, "lin-a", "cp-1", ""); !errors.Is(err, ErrSnapshotConsent) {
		t.Fatalf("checkpoint err = %v, want %v", err, ErrSnapshotConsent)
	}
	if err := svc.GrantSnapshotConsent(context.Background(), admin, "lin-a", "dev-a", "D:/work/demo"); err != nil {
		t.Fatal(err)
	}
	req, err := svc.RequestCheckpoint(context.Background(), admin, "lin-a", "cp-2", "")
	if err != nil {
		t.Fatal(err)
	}
	if req.DeviceID != "dev-a" {
		t.Fatalf("checkpoint device = %s", req.DeviceID)
	}
}

func TestCheckpointSkipsConsentForManagedDirectory(t *testing.T) {
	svc, _ := consentStore(true)
	admin := Caller{Principal: "admin", Admin: true}
	if _, err := svc.RequestCheckpoint(context.Background(), admin, "lin-a", "cp-1", ""); err != nil {
		t.Fatalf("managed directory required consent: %v", err)
	}
}
