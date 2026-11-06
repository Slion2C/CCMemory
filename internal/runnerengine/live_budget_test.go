package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// liveWireServer answers live.publish with a matching receipt and counts the POST
// bodies it receives. Each body is the exact JSON the ControlClient sent.
func liveWireServer(t *testing.T, bodies *atomic.Int64, lastLen *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bodies.Add(1)
		lastLen.Store(int64(len(raw)))
		var q lineage.Request
		if err := json.Unmarshal(raw, &q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(lineage.Result{Live: &lineage.LiveReceipt{
			Kind: q.Live.Kind, BatchID: q.Live.BatchID, Authority: lineage.AuthorityHistoryOnly,
		}})
	}))
}

func liveWireRequest(t *testing.T) lineage.Request {
	t.Helper()
	// A manifest with characters that JSON escapes. The request body is larger than
	// the manifest bytes, so charging only the manifest would under-count.
	manifest := []byte(`{"text":"quote \" and <tag> and unicode 中文 and tab\t"}`)
	return lineage.Request{
		Version: lineage.Version, Action: "live.publish", RequestID: "req-budget", LineageID: "lin-budget",
		Live: lineage.NewLivePublish(lineage.KindProjection, "batch-budget", manifest, false, ""),
	}
}

// The budget is charged with the bytes the liveHub receives. A reservation that equals
// the body length succeeds, and one byte less refuses the send before the request
// leaves the Runner.
func TestLivePublishBudgetMatchesWireBytes(t *testing.T) {
	var bodies, lastLen atomic.Int64
	server := liveWireServer(t, &bodies, &lastLen)
	defer server.Close()
	q := liveWireRequest(t)
	client := &hubclient.ControlClient{HubURL: server.URL}

	probe := &LiveSync{dir: t.TempDir(), budgetMax: 1 << 30, publisher: client}
	if err := probe.publishFunc("tok")(context.Background(), q); err != nil {
		t.Fatalf("probe publish: %v", err)
	}
	wire := lastLen.Load()
	if wire <= int64(len(q.Live.Manifest)) {
		t.Fatalf("fixture must make the body larger than the manifest: body %d manifest %d", wire, len(q.Live.Manifest))
	}

	short := &LiveSync{dir: t.TempDir(), budgetMax: wire - 1, publisher: client}
	before := bodies.Load()
	if err := short.publishFunc("tok")(context.Background(), q); !errors.Is(err, livesync.ErrBudgetRequestTooLarge) {
		t.Fatalf("one byte under the wire size must be refused: %v", err)
	}
	if bodies.Load() != before {
		t.Fatal("a refused charge must not send the request")
	}

	exact := &LiveSync{dir: t.TempDir(), budgetMax: wire, publisher: client}
	if err := exact.publishFunc("tok")(context.Background(), q); err != nil {
		t.Fatalf("a budget equal to the wire size must allow the send: %v", err)
	}
}

// The spent budget is persisted in the data directory. A second worker on the same
// directory, which models a restart, sees it and cannot send again.
func TestLiveBudgetSurvivesRestart(t *testing.T) {
	var bodies, lastLen atomic.Int64
	server := liveWireServer(t, &bodies, &lastLen)
	defer server.Close()
	q := liveWireRequest(t)
	client := &hubclient.ControlClient{HubURL: server.URL}
	dir := t.TempDir()

	probe := &LiveSync{dir: t.TempDir(), budgetMax: 1 << 30, publisher: client}
	if err := probe.publishFunc("tok")(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	wire := lastLen.Load()

	first := &LiveSync{dir: dir, budgetMax: wire, publisher: client}
	if err := first.publishFunc("tok")(context.Background(), q); err != nil {
		t.Fatalf("first send within budget: %v", err)
	}
	restarted := &LiveSync{dir: dir, budgetMax: wire, publisher: client}
	before := bodies.Load()
	if err := restarted.publishFunc("tok")(context.Background(), q); !errors.Is(err, ErrLiveBudget) {
		t.Fatalf("restart must not reset the hourly budget: %v", err)
	}
	if bodies.Load() != before {
		t.Fatal("the restarted worker sent a request with no budget left")
	}
}
