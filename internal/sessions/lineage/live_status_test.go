package lineage

import "testing"

func TestLiveStatusAcceptsBudgetCapacityAsFixedEnum(t *testing.T) {
	for _, code := range []string{"budget", "budget_capacity"} {
		if !validDiagnostic(LiveChannelDiagnostic{Pending: "unacknowledged", ErrorCode: code}) {
			t.Fatalf("known budget code %q was rejected", code)
		}
	}
	if validDiagnostic(LiveChannelDiagnostic{Pending: "unacknowledged", ErrorCode: "budget_capacity: /private/path"}) {
		t.Fatal("raw error details must not become a diagnostic code")
	}
}

func TestLiveStatusBacklogRequiresComparableAcceptedHead(t *testing.T) {
	c := LiveChannelDiagnostic{SourceOffset: 100, AckOffset: 50, GenerationKnown: true, Generation: 2}
	h := &LiveHead{Offset: 75, Generation: 2}
	got := diagnosticBacklog(c, h, true)
	if got == nil || *got != 25 {
		t.Fatal("accepted head backlog")
	}
	c.SourceOffset = 40
	if diagnosticBacklog(c, h, true) != nil {
		t.Fatal("rewritten source claimed zero backlog")
	}
	c.SourceOffset = 100
	c.Generation = 1
	if diagnosticBacklog(c, h, true) != nil {
		t.Fatal("old generation compared")
	}
	c.Generation = 2
	c.AckOffset = 80
	if diagnosticBacklog(c, h, true) != nil {
		t.Fatal("sender ACK greater than accepted compared")
	}
	c.AckOffset = 50
	c.BaselineID = "old"
	h.BaselineCheckpointID = "new"
	if diagnosticBacklog(c, h, false) != nil {
		t.Fatal("different baseline compared")
	}
}
