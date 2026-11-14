package lineage

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// capabilityStore is the smallest real Store for Snapshot's capability list.
// The embedded nil Transaction promotes every method; Snapshot only calls the
// overrides below for an empty admin view.
type capabilityStore struct{}

func (capabilityStore) ProtocolTransaction(_ context.Context, fn func(Transaction) error) error {
	return fn(capabilityTransaction{})
}

type capabilityTransaction struct{ Transaction }

func (capabilityTransaction) States() ([]State, error) { return nil, nil }
func (capabilityTransaction) Copies() ([]Copy, error)  { return nil, nil }
func (capabilityTransaction) WorkspaceCatalog() (WorkspaceCatalog, error) {
	return WorkspaceCatalog{}, nil
}
func (capabilityTransaction) PutWorkspaceCatalog(WorkspaceCatalog) error { return nil }
func (capabilityTransaction) Listening(string) ([]Listening, error)      { return nil, nil }
func (capabilityTransaction) Replacements(string, time.Time) ([]RuntimeReplacement, error) {
	return nil, nil
}

func capabilitySnapshot(t *testing.T, opts Options) Snapshot {
	t.Helper()
	snapshot, err := New(capabilityStore{}, opts).Snapshot(context.Background(), Caller{Principal: "device-1", Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// Empty extras must reproduce the built-in wire list exactly.
func TestSnapshotCapabilitiesWithoutExtrasAreUnchanged(t *testing.T) {
	got := capabilitySnapshot(t, Options{}).Capabilities
	want := []string{CapabilityLivePrefixFence, CapabilityLiveQuotaStatus, CapabilityConnectOnly}
	if !slices.Equal(got, want) {
		t.Fatalf("capabilities = %v, want the built-in %v", got, want)
	}
}

// Extras are copied, deduplicated, validated and appended after the built-ins.
// Unknown but well-formed names stay valid: core is not a capability catalogue.
func TestSnapshotCapabilitiesIncludeValidatedExtrasOnce(t *testing.T) {
	long := strings.Repeat("a", maxCapabilityNameBytes+1)
	got := capabilitySnapshot(t, Options{ExtraCapabilities: []string{
		CapabilityLivePrefixFence,
		"native-attachments/v2",
		"native-attachments/v2",
		"feature-x/v1",
		"",
		"Bad Cap",
		`C:\private\secret`,
		"/absolute/path",
		"a/../b",
		long,
	}}).Capabilities
	want := []string{CapabilityLivePrefixFence, CapabilityLiveQuotaStatus, CapabilityConnectOnly, "native-attachments/v2", "feature-x/v1"}
	if !slices.Equal(got, want) {
		t.Fatalf("capabilities = %v, want %v", got, want)
	}
	for _, capability := range got {
		if strings.Contains(capability, `\`) || strings.Contains(capability, ":") || strings.Contains(capability, " ") {
			t.Fatalf("private or diagnostic text reached the wire: %q", capability)
		}
	}
}

// Snapshot must not alias the caller's slice or its own stored list.
func TestSnapshotCapabilitiesAreDefensiveCopies(t *testing.T) {
	extra := []string{"z-last/v1", "a-first/v1"}
	svc := New(capabilityStore{}, Options{ExtraCapabilities: extra})
	extra[0] = "mutated-after-new"
	first, err := svc.Snapshot(context.Background(), Caller{Principal: "device-1", Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(first.Capabilities, []string{CapabilityLivePrefixFence, CapabilityLiveQuotaStatus, CapabilityConnectOnly, "z-last/v1", "a-first/v1"}) {
		t.Fatalf("extras changed order or were aliased: %v", first.Capabilities)
	}
	first.Capabilities[len(first.Capabilities)-1] = "mutated-snapshot"
	second, err := svc.Snapshot(context.Background(), Caller{Principal: "device-1", Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Capabilities[len(second.Capabilities)-1] != "a-first/v1" {
		t.Fatalf("a caller mutated the stored capability list: %v", second.Capabilities)
	}
}
