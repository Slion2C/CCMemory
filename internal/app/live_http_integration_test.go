package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/devices"
	"agentrepo/internal/live"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/transport/hubclient"

	_ "modernc.org/sqlite"
)

// These tests exercise the app's actual LiveSync scheduler and its production
// capture/publish hooks against a real app Hub listener, SQLite and filesystem
// CAS. Only the native transcript is synthetic. The Hub is in this test process;
// no CLI/model, real credential, synthetic recovery verifier or native resume is
// involved. Simulated scheduling timestamps do not advance the Hub's lease clock.

type liveHTTPSend struct {
	body    []byte
	request lineage.Request
	receipt lineage.LiveReceipt
}

// liveHTTPForwarder forwards bytes to the real Hub. Fault injection discards a
// successful response only AFTER its real live.publish transaction committed.
// It does not generate manifests, receipts or Hub state on the test's behalf.
type liveHTTPForwarder struct {
	target string
	mu     sync.Mutex
	sends  []liveHTTPSend
	drop   bool
}

func (f *liveHTTPForwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	up, err := http.NewRequestWithContext(r.Context(), r.Method, f.target+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	up.Header = r.Header.Clone()
	res, err := http.DefaultClient.Do(up)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	raw, readErr := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if readErr != nil {
		http.Error(w, readErr.Error(), http.StatusBadGateway)
		return
	}
	var q lineage.Request
	var result lineage.Result
	if r.URL.Path == "/api/hub/protocol/actions" && json.Unmarshal(body, &q) == nil && q.Action == "live.publish" && res.StatusCode == http.StatusOK && json.Unmarshal(raw, &result) == nil && result.Live != nil {
		f.mu.Lock()
		f.sends = append(f.sends, liveHTTPSend{body: append([]byte(nil), body...), request: q, receipt: *result.Live})
		drop := f.drop && q.Live.Kind == lineage.KindDelta
		if drop {
			f.drop = false
		}
		f.mu.Unlock()
		if drop {
			// No HTTP response reaches ControlClient, but the real Hub receipt is
			// already recorded above and its live item is durable in SQLite.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
	}
	for name, values := range res.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(raw)
}

func (f *liveHTTPForwarder) accepted(kind string) []liveHTTPSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []liveHTTPSend
	for _, send := range f.sends {
		if send.receipt.Kind == kind {
			out = append(out, send)
		}
	}
	return out
}

func (f *liveHTTPForwarder) dropNextDeltaResponse() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drop = true
}

type liveHTTPFixture struct {
	t         *testing.T
	ctx       context.Context
	hubDir    string
	cfg       Config
	item      sessions.Session
	copy      lineage.Copy
	runtime   lineage.Runtime
	client    *hubclient.ControlClient
	token     string
	forwarder *liveHTTPForwarder
}

func newLiveHTTPFixture(t *testing.T) *liveHTTPFixture {
	t.Helper()
	hubCtx, cancelHub := context.WithCancel(context.Background())
	hubDir := t.TempDir()
	hub := start(t, hubCtx, Config{Kind: Hub, Port: 0, DataDir: hubDir, Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword}})
	t.Cleanup(func() { cancelHub(); hub.wait(t) })
	forwarder := &liveHTTPForwarder{target: "http://" + hub.info.Addr}
	proxy := httptest.NewServer(forwarder)
	t.Cleanup(proxy.Close)
	// Cancellation runs before proxy.Close, then the Hub's shutdown joins its
	// listener before releasing SQLite. Bound each test's real I/O below the
	// 60-second lease; -count creates a fresh context and Hub for every run.
	ctx, cancelRequests := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancelRequests)
	client := &hubclient.ControlClient{HubURL: proxy.URL}

	loginStatus, loginRaw, cookies := liveHTTPAdminJSON(t, ctx, hub.info.Addr, "/api/auth/login", "", `{"password":"`+hubPassword+`"}`)
	if loginStatus != http.StatusOK {
		t.Fatalf("temporary administrator login: HTTP %d, %s", loginStatus, loginRaw)
	}
	cookie := ""
	for _, c := range cookies {
		if c.Name == "agentrepo_session" {
			cookie = c.Value
		}
	}
	if cookie == "" {
		t.Fatal("temporary administrator login did not issue a session")
	}
	status, raw, _ := liveHTTPAdminJSON(t, ctx, hub.info.Addr, "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"synthetic-live-http","allowedRepos":["*"],"confirmAllRepos":true}`)
	var pair devices.PairingToken
	if err := json.Unmarshal(raw, &pair); err != nil || status != http.StatusOK || pair.Token == "" {
		t.Fatalf("temporary pairing: HTTP %d, %v, %s", status, err, raw)
	}
	runtime := lineage.Runtime{DeviceID: "dev_livehttp00000000000000000001", ID: "rt_livehttp000000000000000000001", MachineID: "synthetic-live-machine"}
	token, err := client.Pair(ctx, devices.PairInput{Token: pair.Token, DeviceID: runtime.DeviceID, RuntimeID: runtime.ID, Name: "synthetic-live-http", OS: "test", Arch: "amd64"})
	if err != nil {
		t.Fatalf("pair temporary device over HTTP: %v", err)
	}
	item, _ := newCaptureClaude(t)
	item.RepoKey = "local:synthetic-live-http"
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := fileidentity.ID(item.File)
	if err != nil {
		t.Fatal(err)
	}
	copy := lineage.Copy{ID: "live-http-copy", DeviceID: runtime.DeviceID, HomeID: home, FileInstanceID: identity, NativeKey: item.Key, LineageID: "live-http-lineage"}
	f := &liveHTTPFixture{t: t, ctx: ctx, hubDir: hubDir, item: item, copy: copy, runtime: runtime, client: client, token: token, forwarder: forwarder,
		// This fixture keeps the pre-P1 channel set and canonical cadence so the
		// isolation semantics it proves stay comparable. The default-off
		// projection and short canonical debounce have their own test below.
		cfg: Config{DataDir: t.TempDir(), RunnerConfig: RunnerConfig{HubURL: proxy.URL, DeltaInterval: time.Minute, CanonicalInterval: time.Minute, DeltaBytesPerHour: 32 << 20, LiveProjection: true}}}
	result := f.action("runtime.register", nil)
	if result.Runtime == nil {
		t.Fatal("runtime.register did not return a runtime")
	}
	f.runtime = *result.Runtime
	f.action("lineage.create", func(q *lineage.Request) { q.RepoKey = item.RepoKey })
	f.action("copy.register", nil)
	f.action("observer.register", func(q *lineage.Request) {
		q.Base, q.LocalHead, q.WantLease = lineage.EmptyHead(), lineage.EmptyHead(), true
	})
	return f
}

// Unlike the older app login helper, these setup requests share the fixture's
// deadline too, so a hung authentication request cannot prevent test cleanup.
func liveHTTPAdminJSON(t *testing.T, ctx context.Context, addr, path, cookie, body string) (int, []byte, []*http.Cookie) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://"+addr)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "agentrepo_session", Value: cookie})
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, raw, res.Cookies()
}

func (f *liveHTTPFixture) action(action string, change func(*lineage.Request)) lineage.Result {
	f.t.Helper()
	q := lineage.Request{Version: lineage.Version, Action: action, RequestID: newRequestID(), Runtime: f.runtime, LineageID: f.copy.LineageID, Copy: f.copy}
	if change != nil {
		change(&q)
	}
	result, err := f.client.ProtocolAction(f.ctx, f.token, q)
	if err != nil {
		f.t.Fatalf("%s over real Hub HTTP: %v", action, err)
	}
	return result
}

func (f *liveHTTPFixture) worker() *runnerengine.LiveSync {
	f.t.Helper()
	return f.workerWithBootstrap(f.cfg.LiveBootstrap)
}

func (f *liveHTTPFixture) workerWithBootstrap(bootstrap bool) *runnerengine.LiveSync {
	f.t.Helper()
	source := fixedSource{items: []sessions.Session{f.item}}
	adapters := map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}}
	protocol := runnerProtocol(f.cfg, source, f.client, nil, adapters)
	protocol.DeferBodies = true
	// No test overrides of store, Publish, Capture, resumeProbe or stateEngine.
	worker := runnerengine.NewLiveSync(runnerengine.Options{
		DataDir: f.cfg.DataDir, HubURL: f.cfg.HubURL, State: f.cfg.recoveryEngine(),
		DeltaInterval: f.cfg.DeltaInterval, DeltaBytesPerHour: f.cfg.DeltaBytesPerHour,
		LiveBootstrap: bootstrap, CanonicalInterval: f.cfg.CanonicalInterval,
		LiveProjection: f.cfg.LiveProjection, AutoListen: true,
	}, protocol, source, f.client, adapters)
	f.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := worker.ClosePreparations(ctx); err != nil {
			f.t.Errorf("close live preparations: %v", err)
		}
	})
	return worker
}

func (f *liveHTTPFixture) snapshot() (lineage.Snapshot, lineage.State) {
	f.t.Helper()
	snapshot, err := f.client.ProtocolSnapshot(f.ctx, f.token)
	if err != nil {
		f.t.Fatalf("real Hub snapshot: %v", err)
	}
	for _, state := range snapshot.States {
		if state.ID == f.copy.LineageID {
			return snapshot, state
		}
	}
	f.t.Fatal("registered lineage absent from HTTP snapshot")
	return lineage.Snapshot{}, lineage.State{}
}

func (f *liveHTTPFixture) pass(worker *runnerengine.LiveSync, now time.Time) error {
	f.t.Helper()
	_, state := f.snapshot()
	if state.Lease == nil {
		f.t.Fatal("synthetic observed lease unexpectedly missing")
	}
	// Keep real authority fresh even on a slow machine. Only debounce time is
	// simulated; the lease and epoch come from genuine Hub heartbeat actions.
	f.action("observer.heartbeat", func(q *lineage.Request) { q.Claim = state.Lease.Claim })
	snapshot, state := f.snapshot()
	return worker.SyncLease(f.ctx, now, f.token, snapshot, state)
}

func (f *liveHTTPFixture) page(kind string) lineage.LivePage {
	f.t.Helper()
	page, err := f.client.ProtocolLiveItems(f.ctx, f.token, f.copy.LineageID, kind, 0, 128)
	if err != nil {
		f.t.Fatalf("read %s from real Hub: %v", kind, err)
	}
	return page
}

func (f *liveHTTPFixture) cas(digest string) []byte {
	f.t.Helper()
	if !lineage.ValidHash(digest) {
		f.t.Fatalf("invalid CAS reference %q", digest)
	}
	raw, err := os.ReadFile(filepath.Join(contentfs.ObjectsDir(f.hubDir), digest[:2], digest))
	if err != nil {
		f.t.Fatalf("read real Hub CAS %s: %v", digest, err)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest {
		f.t.Fatalf("real Hub CAS digest mismatch for %s", digest)
	}
	return raw
}

func (f *liveHTTPFixture) append(role string, content any) {
	f.t.Helper()
	file, err := os.OpenFile(f.item.File, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	_, writeErr := io.WriteString(file, claudeLine(f.t, f.item.CWD, role, content)+"\n")
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		f.t.Fatal(err)
	}
}

func (f *liveHTTPFixture) ledger(worker *runnerengine.LiveSync) livesync.Ledger {
	f.t.Helper()
	ledger, ok, err := (livesync.LedgerStore{Dir: worker.Dir()}).Load(f.copy.LineageID)
	if err != nil || !ok {
		f.t.Fatalf("durable live ledger absent: %v", err)
	}
	return ledger
}

func (f *liveHTTPFixture) bootstrap(worker *runnerengine.LiveSync, now time.Time) lineage.Checkpoint {
	f.t.Helper()
	worker.SetBootstrap(true)
	if err := f.pass(worker, now); err != nil {
		f.t.Fatal(err)
	}
	if err := f.pass(worker, now.Add(61*time.Second)); err != nil {
		f.t.Fatalf("real bootstrap capture and checkpoint.put: %v", err)
	}
	_, state := f.snapshot()
	// Complete native packages may be attempted even without a trusted resume
	// proof; that policy must not upgrade their actual partial evidence label.
	if len(state.Checkpoints) != 1 || !state.Restorable {
		f.t.Fatalf("bootstrap must store one checkpoint eligible for a restore attempt: %+v", state)
	}
	for _, cp := range state.Checkpoints {
		if cp.Recoverability != "partial" || cp.CaptureMode != "live" || cp.CoversThrough != state.HistoryHead {
			f.t.Fatalf("production bootstrap checkpoint = %+v", cp)
		}
		f.cas(cp.Manifest)
		for _, object := range cp.Objects {
			f.cas(object)
		}
		return cp
	}
	f.t.Fatal("missing bootstrap checkpoint")
	return lineage.Checkpoint{}
}

func TestLiveSyncHTTPIntegrationProjectionCanonicalAndDelta(t *testing.T) {
	f := newLiveHTTPFixture(t)
	worker := f.worker()
	now := time.Now()
	if err := f.pass(worker, now); err != nil {
		t.Fatal(err)
	}
	if err := f.pass(worker, now.Add(6*time.Second)); err != nil {
		t.Fatalf("baseline-free projection through real HTTP: %v", err)
	}
	_, state := f.snapshot()
	if state.HistoryHead != lineage.EmptyHead() || len(state.Checkpoints) != 0 {
		t.Fatal("near-real-time projection moved canonical history or created a baseline")
	}
	projection := f.page(lineage.KindProjection)
	if projection.Authority != lineage.AuthorityHistoryOnly || len(projection.Items) != 2 {
		t.Fatalf("actual projection page = %+v", projection)
	}
	for _, item := range projection.Items {
		if item.Projection == nil || len(item.Projection.Messages) != 1 || item.Authority != lineage.AuthorityHistoryOnly {
			t.Fatalf("synthetic text was not projected: %+v", item)
		}
		f.cas(item.ManifestSHA256)
	}
	accepted := f.forwarder.accepted(lineage.KindProjection)
	if len(accepted) != 1 || accepted[0].receipt.Canonical || accepted[0].receipt.Recoverable || accepted[0].receipt.Offset != mustSize(t, f.item.File) {
		t.Fatalf("real Hub projection receipt = %+v", accepted)
	}
	// No baseline was authorized. The due pass flushes canonical bodies but the
	// delta channel remains blocked, independently of the successful projection.
	if err := f.pass(worker, now.Add(61*time.Second)); !errors.Is(err, runnerengine.ErrNeedBaseline) {
		t.Fatalf("delta without a native baseline must remain partial/unavailable: %v", err)
	}
	_, state = f.snapshot()
	if state.HistoryHead.Records != 2 || len(state.Checkpoints) != 0 || len(f.page(lineage.KindDelta).Items) != 0 {
		t.Fatalf("deferred canonical flush / no-baseline state = %+v", state)
	}
	history, err := f.client.ProtocolHistory(f.ctx, f.token, state.ID, 0)
	if err != nil || len(history.Lines) != 2 || history.Through != state.HistoryHead {
		t.Fatalf("canonical tail did not reach the real Hub: %+v, %v", history, err)
	}

	// Bootstrap is explicit and uses production capture, BlobClient uploads and
	// production Hub verification. No test verifier upgrades partial to verified.
	f.bootstrap(worker, now.Add(62*time.Second))
	_, state = f.snapshot()
	if len(state.Checkpoints) != 1 || !state.Restorable {
		t.Fatalf("production partial baseline = %+v", state)
	}
	base := f.ledger(worker)
	cp := state.Checkpoints[base.Baseline.CheckpointID]
	if cp.ID == "" || cp.Recoverability != "partial" || cp.CoversThrough != state.HistoryHead {
		t.Fatalf("ledger must reference the real committed partial checkpoint: %+v", cp)
	}
	f.cas(cp.Manifest)
	for _, digest := range cp.Objects {
		f.cas(digest)
	}

	f.append("user", "HTTP delta appended question")
	f.append("assistant", "HTTP delta appended answer")
	if err := f.pass(worker, now.Add(120*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := f.pass(worker, now.Add(126*time.Second)); err != nil {
		t.Fatal(err)
	}
	_, beforeDelta := f.snapshot()
	if beforeDelta.HistoryHead != cp.CoversThrough {
		t.Fatal("new projection must not prematurely flush deferred canonical bodies")
	}
	if err := f.pass(worker, now.Add(181*time.Second)); err != nil {
		t.Fatalf("canonical flush + delta from actual LiveSync: %v", err)
	}
	ledger := f.ledger(worker)
	if ledger.Offset != mustSize(t, f.item.File) || ledger.LivePublished != cp.ID {
		t.Fatalf("real delta receipt did not commit the durable sender ledger: %+v", ledger)
	}
	page := f.page(lineage.KindDelta)
	if page.Authority != lineage.AuthorityPartial || len(page.Items) != 1 {
		t.Fatalf("real delta read = %+v", page)
	}
	item := page.Items[0]
	if item.Delta == nil || item.Delta.FromOffset != cp.NativeCut.Offset || item.Delta.ToOffset != ledger.Offset || item.BaselineCheckpointID != cp.ID {
		t.Fatalf("delta does not cover exactly the appended range: %+v", item)
	}
	f.cas(item.ManifestSHA256)
	f.cas(item.Delta.ScopeSHA256)
	acceptedDelta := f.forwarder.accepted(lineage.KindDelta)
	if len(acceptedDelta) != 1 || acceptedDelta[0].receipt.Authority != lineage.AuthorityPartial || acceptedDelta[0].receipt.Canonical || acceptedDelta[0].receipt.Recoverable || acceptedDelta[0].receipt.Offset != ledger.Offset {
		t.Fatalf("real Hub delta receipt = %+v", acceptedDelta)
	}
	_, state = f.snapshot()
	if state.HistoryHead.Records != 4 || state.Recoverable {
		t.Fatalf("final canonical head / recovery flags = %+v", state)
	}
	hits, err := f.client.ProtocolLiveSearch(f.ctx, f.token, state.ID, "HTTP delta appended question", 10)
	if err != nil || len(hits.Hits) != 1 || hits.Authority != lineage.AuthorityHistoryOnly {
		t.Fatalf("real Hub projection search = %+v, %v", hits, err)
	}
}

// Production defaults: canonical history follows its short quiet period, and the
// opt-in projection channel never runs. The Hub conversation view reads that
// canonical history, so nothing should be duplicated or stored for projection.
func TestLiveSyncHTTPIntegrationDefaultFlushesCanonicalWithoutProjection(t *testing.T) {
	f := newLiveHTTPFixture(t)
	f.cfg.LiveProjection = false
	f.cfg.CanonicalInterval = livesync.DefaultCanonicalQuiet
	worker := f.worker()
	now := time.Now()
	if err := f.pass(worker, now); err != nil {
		t.Fatal(err)
	}
	// The canonical quiet period is five seconds; the delta interval is a minute.
	if err := f.pass(worker, now.Add(6*time.Second)); err != nil {
		t.Fatalf("default canonical flush through real Hub HTTP: %v", err)
	}
	_, state := f.snapshot()
	if state.HistoryHead.Records != 2 {
		t.Fatalf("canonical history did not follow its short debounce: %+v", state.HistoryHead)
	}
	history, err := f.client.ProtocolHistory(f.ctx, f.token, state.ID, 0)
	if err != nil || len(history.Lines) != 2 || history.Through != state.HistoryHead {
		t.Fatalf("canonical tail did not reach the real Hub: %+v, %v", history, err)
	}
	// Nothing was planned, uploaded or published for projection, and no
	// projection cursor was created.
	if page := f.page(lineage.KindProjection); len(page.Items) != 0 {
		t.Fatalf("projection was stored while disabled: %+v", page)
	}
	if accepted := f.forwarder.accepted(lineage.KindProjection); len(accepted) != 0 {
		t.Fatalf("projection was published while disabled: %+v", accepted)
	}
	if projection, err := (livesync.ProjectionStore{Dir: worker.Dir()}).LoadState(f.copy.LineageID); err != nil || projection.Generation != 0 {
		t.Fatalf("disabled projection wrote a cursor: %+v, %v", projection, err)
	}
	// The disabled channel still reports itself as idle, keeping live-status/v1
	// backwards compatible.
	if err := f.pass(worker, now.Add(12*time.Second)); err != nil {
		t.Fatal(err)
	}
	statusFiles, err := filepath.Glob(filepath.Join(worker.Dir(), "status-*.json"))
	if err != nil || len(statusFiles) != 1 {
		t.Fatalf("runner diagnostics absent: %v, %v", statusFiles, err)
	}
	statusRaw, err := os.ReadFile(statusFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	var status livesync.Status
	if err := json.Unmarshal(statusRaw, &status); err != nil {
		t.Fatal(err)
	}
	if status.Projection.Pending != "none" || status.Projection.HasMore {
		t.Fatalf("disabled projection reported pending work: %+v", status.Projection)
	}

	// The fresh Hub stored no projection live items, CAS references or objects:
	// canonical bodies live in protocol_history, so any CAS object here would be
	// a duplicated projection copy.
	if got := hubRowCount(t, f.hubDir, `SELECT COUNT(*) FROM protocol_live_items WHERE kind = 'projection'`); got != 0 {
		t.Fatalf("disabled projection stored %d Hub live items", got)
	}
	if got := hubRowCount(t, f.hubDir, `SELECT COUNT(*) FROM blob_refs WHERE kind = 'history-projection'`); got != 0 {
		t.Fatalf("disabled projection stored %d Hub CAS references", got)
	}
	if got := countFiles(t, contentfs.ObjectsDir(f.hubDir)); got != 0 {
		t.Fatalf("disabled projection stored %d CAS objects", got)
	}

	// The delta channel still follows its own 60-second schedule. Bootstrap is
	// explicit here; no projection work is allowed to appear around it.
	cp := f.bootstrap(worker, now.Add(12*time.Second))
	if cp.ID == "" {
		t.Fatal("baseline with the default channel set produced no checkpoint")
	}
	f.append("user", "default delta question")
	f.append("assistant", "default delta answer")
	if err := f.pass(worker, now.Add(79*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := f.pass(worker, now.Add(85*time.Second)); err != nil {
		t.Fatalf("canonical flush before the delta: %v", err)
	}
	if err := f.pass(worker, now.Add(145*time.Second)); err != nil {
		t.Fatalf("delta at its 60-second quiet period: %v", err)
	}
	if accepted := f.forwarder.accepted(lineage.KindDelta); len(accepted) != 1 {
		t.Fatalf("default delta was not published at 60s: %+v", accepted)
	}
	_, state = f.snapshot()
	if state.HistoryHead.Records != 4 {
		t.Fatalf("canonical head after the default delta round: %+v", state.HistoryHead)
	}
	if page := f.page(lineage.KindProjection); len(page.Items) != 0 {
		t.Fatalf("projection appeared during the delta round: %+v", page)
	}
	if got := hubRowCount(t, f.hubDir, `SELECT COUNT(*) FROM protocol_live_items WHERE kind = 'projection'`); got != 0 {
		t.Fatalf("delta round stored %d projection live items", got)
	}
	if got := hubRowCount(t, f.hubDir, `SELECT COUNT(*) FROM blob_refs WHERE kind = 'history-projection'`); got != 0 {
		t.Fatalf("delta round stored %d projection CAS references", got)
	}
}

// hubRowCount reads one scalar from a stopped-or-running Hub database. The
// connection is read-only, so it cannot disturb a live Hub's SQLite state.
func hubRowCount(t *testing.T, hubDir, query string) int {
	t.Helper()
	path := filepath.ToSlash(databasePath(hubDir))
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("read Hub row count (%s): %v", query, err)
	}
	return n
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, entry := range entries {
		if entry.IsDir() {
			n += countFiles(t, filepath.Join(dir, entry.Name()))
			continue
		}
		n++
	}
	return n
}

func TestLiveSyncHTTPIntegrationLostDeltaACKReplaysAfterWorkerRestart(t *testing.T) {
	f := newLiveHTTPFixture(t)
	worker := f.worker()
	now := time.Now()
	cp := f.bootstrap(worker, now)
	original := f.ledger(worker)
	f.append("user", "durable HTTP delta with a lost reply")
	if err := f.pass(worker, now.Add(120*time.Second)); err != nil {
		t.Fatal(err)
	}
	f.forwarder.dropNextDeltaResponse()
	if err := f.pass(worker, now.Add(181*time.Second)); err == nil {
		t.Fatal("discarding the real accepted HTTP response must fail the sender pass")
	}
	if got := f.ledger(worker); got.Offset != original.Offset || got.LivePublished != "" {
		t.Fatalf("lost ACK advanced the sender ledger: %+v", got)
	}
	page := f.page(lineage.KindDelta)
	if len(page.Items) != 1 || page.Items[0].BaselineCheckpointID != cp.ID {
		t.Fatalf("real Hub must have committed the delta before response loss: %+v", page)
	}
	tasks := livesync.TaskStore{Dir: filepath.Join(worker.Dir(), "deltas")}
	pending, err := tasks.Load()
	if err != nil || len(pending) != 1 || pending[0].State != livesync.StateManifestUploaded {
		t.Fatalf("lost-ACK task was not persisted for replay: %+v, %v", pending, err)
	}
	// Recreate only the live sender with the same local data directory. The real
	// Hub, token/runtime/lease and SQLite remain unchanged. This is worker-restart
	// replay, not a new Runner runtime or an independent Hub process test.
	restarted := f.worker()
	if err := f.pass(restarted, now.Add(182*time.Second)); err != nil {
		t.Fatalf("durable replay through real Hub HTTP: %v", err)
	}
	if got := f.ledger(restarted); got.Offset != mustSize(t, f.item.File) || got.LivePublished != cp.ID {
		t.Fatalf("replayed actual receipt did not commit sender ledger: %+v", got)
	}
	if pending, err := tasks.Load(); err != nil || len(pending) != 0 {
		t.Fatalf("ACKed task remains pending: %+v, %v", pending, err)
	}
	accepted := f.forwarder.accepted(lineage.KindDelta)
	if len(accepted) != 2 || !bytes.Equal(accepted[0].body, accepted[1].body) || accepted[0].receipt != accepted[1].receipt {
		t.Fatalf("replay must send identical bytes and receive the original real receipt: %+v", accepted)
	}
	if after := f.page(lineage.KindDelta); len(after.Items) != 1 || after.Items[0].Seq != page.Items[0].Seq {
		t.Fatalf("replay duplicated a real Hub live item: before %+v, after %+v", page, after)
	}
}

func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// claudeLine is one Claude-shaped record with the given message content.
func claudeLine(t *testing.T, cwd, role string, content any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type": role, "sessionId": captureSessionID, "cwd": cwd, "version": "2.1.316",
		"message": map[string]any{"role": role, "content": content},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func mustSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}
