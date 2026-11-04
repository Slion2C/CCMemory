package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/sqlite"
)

const seamSecret = "TOOL-STDOUT-SECRET"

// seamHub serves the Hub protocol over HTTP from the real lineage engine and a
// real sqlite store. It counts request bytes per action and can apply a batch
// and then drop its response, which is the lost-ACK case.
type seamHub struct {
	svc *lineage.Service
	mu  sync.Mutex
	// bytesByAction counts request body bytes for each protocol action.
	bytesByAction map[string]int64
	// secretBatches counts history.batch requests whose body carries tool output.
	secretBatches int
	// batchIDs lists every history.batch request that reached the server.
	batchIDs []string
	dropNext bool
}

var seamCaller = lineage.Caller{Principal: "device:a", DeviceID: "a", Repos: []string{"*"}}

func (h *seamHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/hub/protocol/snapshot":
		snap, err := h.svc.Snapshot(r.Context(), seamCaller)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(snap)
	case r.Method == http.MethodPost && r.URL.Path == "/api/hub/protocol/actions":
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.bytesByAction = countAdd(h.bytesByAction, "all", int64(len(body)))
		var q lineage.Request
		if err := json.Unmarshal(body, &q); err != nil {
			h.mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.bytesByAction = countAdd(h.bytesByAction, q.Action, int64(len(body)))
		if q.Action == "history.batch" {
			h.batchIDs = append(h.batchIDs, q.BatchID)
			if bytes.Contains(body, []byte(seamSecret)) {
				h.secretBatches++
			}
		}
		drop := h.dropNext && q.Action == "history.batch"
		if drop {
			h.dropNext = false
		}
		h.mu.Unlock()
		res, err := h.svc.Apply(r.Context(), seamCaller, q)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if drop {
			// Committed on the Hub, but the response never reaches the Runner.
			http.Error(w, "response lost", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	default:
		http.NotFound(w, r)
	}
}

func countAdd(m map[string]int64, key string, n int64) map[string]int64 {
	if m == nil {
		m = map[string]int64{}
	}
	m[key] += n
	return m
}

// seamFixture builds a real Hub engine behind httptest and a Runner whose
// transport is the real ControlClient.
type seamFixture struct {
	hub    *seamHub
	client *ControlClient
	p      *runner.ProtocolRunner
	file   string
	srv    *httptest.Server
}

func newSeamFixture(t *testing.T) seamFixture {
	t.Helper()
	dir := t.TempDir()
	home := t.TempDir()
	file := filepath.Join(home, "session.jsonl")
	if err := os.WriteFile(file, []byte("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"hello\"}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	hub := &seamHub{svc: lineage.New(store, lineage.Options{})}
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	client := &ControlClient{HubURL: srv.URL}
	src := seamSource{item: sessions.Session{Key: "native", Agent: "claude", ID: "id", File: file, Home: home, RepoKey: "git:repo"}}
	p := &runner.ProtocolRunner{Dir: dir, Transport: client, Source: src, Adapters: map[string]sessions.TranscriptAdapter{"claude": claude.Transcript{}}}
	if err := p.Bind("a", "runtime-seam"); err != nil {
		t.Fatal(err)
	}
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	// The first Step legitimately sends the initial user record. Counting starts
	// after it, so each test measures only what happens after deferral.
	hub.mu.Lock()
	hub.bytesByAction = nil
	hub.batchIDs = nil
	hub.secretBatches = 0
	hub.mu.Unlock()
	t.Cleanup(func() { _ = p.Close() })
	return seamFixture{hub: hub, client: client, p: p, file: file, srv: srv}
}

type seamSource struct{ item sessions.Session }

func (s seamSource) Snapshot(context.Context, string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	return []sessions.Session{s.item}, nil, nil
}

func appendSeamTool(t *testing.T, file string) {
	t.Helper()
	line := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + seamSecret + `"}]}}` + "\n"
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.WriteString(f, line); err != nil {
		t.Fatal(err)
	}
}

func seamState(t *testing.T, c *ControlClient) lineage.State {
	t.Helper()
	snap, err := c.ProtocolSnapshot(context.Background(), "token")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.States) == 0 {
		t.Fatal("no lineage state")
	}
	return snap.States[0]
}

func seamScan(t *testing.T, file string) lineage.Transcript {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scan, err := lineage.ReadTranscript(context.Background(), f, claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	return scan
}

// Over real HTTP, a deferred Step sends no tool output. Only the flush does, and
// the flush goes through the Hub's expectedHead chain.
func TestSeamDeferredStepSendsNoToolBodyOverHTTP(t *testing.T) {
	f := newSeamFixture(t)
	f.p.DeferBodies = true
	before := seamState(t, f.client)
	appendSeamTool(t, f.file)
	if err := f.p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if f.hub.secretBatches != 0 {
		t.Fatalf("Step sent %d request(s) carrying tool output over HTTP", f.hub.secretBatches)
	}
	if got := seamState(t, f.client).HistoryHead; got != before.HistoryHead {
		t.Fatal("the canonical head must not move before the flush")
	}
}

// Control: without deferral the same Step does send the tool output over HTTP.
// This shows the deferred test is not vacuous.
func TestSeamControlUndeferredStepSendsToolBody(t *testing.T) {
	f := newSeamFixture(t)
	appendSeamTool(t, f.file)
	if err := f.p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if f.hub.secretBatches == 0 {
		t.Fatal("control: an undeferred Step must carry the tool output, or the deferral test proves nothing")
	}
}

// A lost ACK after a committed batch is retried with the same batch ID and the
// same expectedHead. The Hub answers from its receipt, and the head moves once.
func TestSeamFlushLostACKReplaysSameBatch(t *testing.T) {
	f := newSeamFixture(t)
	f.p.DeferBodies = true
	appendSeamTool(t, f.file)
	if err := f.p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	stale := seamState(t, f.client)
	scan := seamScan(t, f.file)
	cp := lineage.Copy{ID: stale.Lease.CopyID}

	f.hub.dropNext = true
	s := stale
	if err := f.p.FlushCanonical(context.Background(), "token", stale.Lease.Runtime, &s, cp, scan, nil, nil); err == nil {
		t.Fatal("the dropped response must surface as an error")
	}
	// Same stale view, as a restarted process would replay its persisted request.
	s = stale
	if err := f.p.FlushCanonical(context.Background(), "token", stale.Lease.Runtime, &s, cp, scan, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.hub.batchIDs) < 2 || f.hub.batchIDs[0] != f.hub.batchIDs[1] {
		t.Fatalf("the replay must reuse the batch ID: %v", f.hub.batchIDs)
	}
	head := seamState(t, f.client).HistoryHead
	if head != scan.Heads[len(scan.Heads)-1] {
		t.Fatalf("head %+v must reach the local tail once", head)
	}
}

// Bytes on the wire: the deferred Step is metadata only. The flush carries the
// bodies, so the byte count rises at flush time and not before.
func TestSeamWireBytesRiseOnlyAtFlush(t *testing.T) {
	f := newSeamFixture(t)
	f.p.DeferBodies = true
	appendSeamTool(t, f.file)
	if err := f.p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	f.hub.mu.Lock()
	beforeFlush := f.hub.bytesByAction["history.batch"]
	f.hub.mu.Unlock()
	if beforeFlush != 0 {
		t.Fatalf("history.batch bytes before any flush: %d", beforeFlush)
	}
	s := seamState(t, f.client)
	if err := f.p.FlushCanonical(context.Background(), "token", s.Lease.Runtime, &s, lineage.Copy{ID: s.Lease.CopyID}, seamScan(t, f.file), nil, nil); err != nil {
		t.Fatal(err)
	}
	f.hub.mu.Lock()
	afterFlush := f.hub.bytesByAction["history.batch"]
	f.hub.mu.Unlock()
	if afterFlush == 0 {
		t.Fatal("the flush must send the held body")
	}
}
