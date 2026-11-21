package sqlite

import (
	"context"
	"testing"
)

// TestSyncBoundarySurfacesDeviceLookupFailure proves a storage failure in the
// device display-name lookup is no longer reported as "unknown device". The
// devices table is made unavailable only for the duration of this test.
func TestSyncBoundarySurfacesDeviceLookupFailure(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.write.Exec(`ALTER TABLE devices RENAME TO devices_unavailable`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncBoundary(context.Background(), "missing", "key", false); err == nil {
		t.Fatal("device lookup storage failure was swallowed")
	}
}

// TestSyncBoundaryMissingDeviceIsNotAnError keeps the compatible fallback: an
// absent device row stays a boundary with an empty display name.
func TestSyncBoundaryMissingDeviceIsNotAnError(t *testing.T) {
	s := openTestStore(t)
	b, err := s.SyncBoundary(context.Background(), "no-such-device", "no-such-session", false)
	if err != nil {
		t.Fatalf("missing device must not be a storage error: %v", err)
	}
	if b.DeviceName != "" || b.DeviceID != "no-such-device" {
		t.Fatalf("boundary = %+v", b)
	}
}
