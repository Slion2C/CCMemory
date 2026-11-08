package runnerengine

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// This drives the actual live objectStore through real HTTP/SQLite/CAS, with
// one fresh worker per request. Frozen projection paths may be reused for later
// content: the cursor key must include the digest, not just the path or size.
func TestScheduledBlobOneRequestPerUnitSurvivesRestartAndPathReuse(t *testing.T) {
	f := newLiveHTTPFixture(t)
	trace := &liveBlobRecordingTransport{}
	path := filepath.Join(t.TempDir(), "pending.json")
	payload := bytes.Repeat([]byte("a"), 80<<10)
	clock := schedT0
	var totalReserved int64
	for object := 0; object < 2; object++ {
		if object == 1 {
			payload = bytes.Repeat([]byte("b"), len(payload))
		}
		if err := os.WriteFile(path, payload, 0600); err != nil {
			t.Fatal(err)
		}
		got := ""
		for step := 0; step < 30 && got == ""; step++ {
			if step > 0 && step%4 == 0 {
				clock = clock.Add(time.Hour)
			}
			worker := f.worker()
			worker.budgetMax = 64 << 10
			worker.clock = func() time.Time { return clock }
			store := worker.objectStore(f.token, f.copy, f.runtime.DeviceID, f.item.RepoKey, f.copy.LineageID).(*LiveBlobStore)
			store.Client.HTTPClient = &http.Client{Transport: trace}
			before := len(trace.requests)
			flow := liveFlow{channel: "delta", run: func(ctx context.Context, _ *liveTurn) error {
				var err error
				got, err = store.PutFile(ctx, "event-delta-dep", path)
				return err
			}}
			var spent int64
			var err error
			settled := false
			for preparePass := 0; preparePass < 4; preparePass++ {
				unitBefore := len(trace.requests)
				spent, err = worker.runUnit(f.ctx, schedTurns(f.copy.LineageID)[0], liveFlowID{f.copy.LineageID, "delta"}, flow)
				if len(trace.requests)-unitBefore > 1 {
					t.Fatal("one unit sent more than one request")
				}
				if err != nil || got != "" || len(trace.requests) > unitBefore {
					settled = true
					break
				}
				if spent != 0 {
					t.Fatal("read-only preparation charged unsent bytes")
				}
				if err := worker.waitPreparations(f.ctx); err != nil {
					t.Fatal(err)
				}
			}
			if !settled {
				t.Fatal("prepared frozen object never reached its single request")
			}
			if err != nil && err != ErrLiveBudget {
				t.Fatalf("object %d step %d: %v", object, step, err)
			}
			n := len(trace.requests) - before
			if n > 1 {
				t.Fatalf("one scheduled unit sent %d HTTP attempts", n)
			}
			var wire int64
			for _, q := range trace.requests[before:] {
				wire += int64(len(q.body))
			}
			if spent != wire {
				t.Fatalf("reservation %d != exact sent request bodies %d", spent, wire)
			}
			totalReserved += spent
			if err == ErrLiveBudget {
				clock = clock.Add(time.Hour)
			}
		}
		if got == "" {
			t.Fatal("stepped object never completed")
		}
		if !bytes.Equal(f.cas(got), payload) {
			t.Fatal("completed cursor reused the previous pathname's bytes")
		}
	}
	inits := 0
	var wire int64
	for _, q := range trace.requests {
		wire += int64(len(q.body))
		if q.path == "/api/hub/blob-uploads" {
			inits++
		}
	}
	if inits != 2 {
		t.Fatalf("expected one init per distinct object across restarts, got %d", inits)
	}
	if totalReserved != wire {
		t.Fatalf("total reserved %d != HTTP bodies %d", totalReserved, wire)
	}
}
