package runnerengine

import (
	"errors"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func TestLiveBlobOversizedInitCanAttemptPayloadBeforeYield(t *testing.T) {
	live := &LiveSync{dir: t.TempDir(), budgetMax: 10000, unitLimit: 4096}
	store := live.objectStore("tok", lineage.Copy{ID: "copy", NativeKey: "session"}, "device", "project", "lineage").(*LiveBlobStore)
	if err := store.Client.OnSend(5000); err != nil {
		t.Fatal(err)
	}
	if err := store.Client.OnSend(100); !errors.Is(err, errUnitYield) {
		t.Fatalf("expected soft yield before plan: %v", err)
	}
	// After a valid non-dedupe init, allow one request even when init alone
	// crossed the soft quantum. Otherwise every resumed call sends only init.
	if err := store.Client.OnUploadPlan(5000, 100); err != nil {
		t.Fatal(err)
	}
	if err := store.Client.OnSend(100); err != nil {
		t.Fatalf("payload made no progress: %v", err)
	}
	if err := store.Client.OnSend(100); !errors.Is(err, errUnitYield) {
		t.Fatalf("unit did not yield after progress: %v", err)
	}
	if live.unitSpent != 5100 {
		t.Fatalf("yield charged unsent bytes: %d", live.unitSpent)
	}
}

func TestLiveBlobProgressAllowanceNeverBypassesWindowBudget(t *testing.T) {
	live := &LiveSync{dir: t.TempDir(), budgetMax: 5050, unitLimit: 4096}
	store := live.objectStore("tok", lineage.Copy{ID: "copy", NativeKey: "session"}, "device", "project", "lineage").(*LiveBlobStore)
	if err := store.Client.OnSend(5000); err != nil {
		t.Fatal(err)
	}
	if err := store.Client.OnUploadPlan(5000, 100); err != nil {
		t.Fatal(err)
	}
	if err := store.Client.OnSend(100); !errors.Is(err, ErrLiveBudget) {
		t.Fatalf("hard budget bypassed: %v", err)
	}
	if live.unitSpent != 5000 {
		t.Fatalf("refused payload counted as sent: %d", live.unitSpent)
	}
}
