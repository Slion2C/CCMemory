package runnerengine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/transport/hubclient"
)

const liveBlobBackoffKind = "event-delta-scope"

// liveBlobThrottleTransport refuses the first `refuse` requests that match, with
// HTTP 429 and the given Retry-After. A refused request never reaches the Hub. It
// is still recorded as a wire attempt, because the runner sent its bytes first.
type liveBlobThrottleTransport struct {
	trace      *liveBlobRecordingTransport
	match      func(*http.Request) bool
	refuse     int
	retryAfter string
	refused    []liveBlobWireRequest
}

func (r *liveBlobThrottleTransport) RoundTrip(q *http.Request) (*http.Response, error) {
	if r.refuse == 0 || !r.match(q) {
		return r.trace.RoundTrip(q)
	}
	r.refuse--
	body, err := q.GetBody()
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		return nil, err
	}
	wire := liveBlobWireRequest{q.Method, q.URL.Path, raw}
	r.trace.requests = append(r.trace.requests, wire)
	r.refused = append(r.refused, wire)
	return &http.Response{
		Status:        "429 Too Many Requests",
		StatusCode:    http.StatusTooManyRequests,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {"application/json"}, "Retry-After": {r.retryAfter}},
		Body:          io.NopCloser(strings.NewReader(`{"error":"blob upload quota exceeded"}`)),
		ContentLength: -1,
		Request:       q,
	}, nil
}

func liveBlobPartPUT(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/")
}

func liveBlobInitPOST(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/hub/blob-uploads"
}

func liveBlobDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// liveBlobThrottleWorker builds a worker and its scheduled store. The clock is read
// through the pointer, so a test advances time for the worker and the store alike.
func liveBlobThrottleWorker(f *liveHTTPFixture, clock *time.Time, transport http.RoundTripper) (*LiveSync, *LiveBlobStore) {
	worker := f.worker()
	worker.budgetMax = 64 << 10
	worker.clock = func() time.Time { return *clock }
	store := worker.objectStore(f.token, f.copy, f.runtime.DeviceID, f.item.RepoKey, f.copy.LineageID).(*LiveBlobStore)
	store.Client.HTTPClient = &http.Client{Transport: transport}
	return worker, store
}

type liveBlobUnit struct {
	got   string
	spent int64
	err   error
	sent  int
}

// runLiveBlobUnit runs one scheduled unit of PutFile. It returns after the first
// pass that sends a request, finishes, or fails. A pass that only prepares local
// hash work is retried once the preparation is ready, as the scheduler would do.
func runLiveBlobUnit(t *testing.T, f *liveHTTPFixture, worker *LiveSync, store *LiveBlobStore, trace *liveBlobRecordingTransport, path string) liveBlobUnit {
	t.Helper()
	var out liveBlobUnit
	flow := liveFlow{channel: "delta", run: func(ctx context.Context, _ *liveTurn) error {
		out.got, out.err = store.PutFile(ctx, liveBlobBackoffKind, path)
		return out.err
	}}
	for pass := 0; pass < 4; pass++ {
		before := len(trace.requests)
		// runUnit returns the same non-yield error the flow recorded in out.err.
		spent, _ := worker.runUnit(f.ctx, schedTurns(f.copy.LineageID)[0], liveFlowID{f.copy.LineageID, "delta"}, flow)
		out.spent, out.sent = spent, len(trace.requests)-before
		if out.err != errUnitYield || out.sent > 0 || out.got != "" {
			return out
		}
		if err := worker.waitPreparations(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func readLiveBlobFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// requireLiveBlobThrottle checks what the operator sees: a typed throttle refusal
// whose text is the fixed static string. It is never a silent yield, and it never
// carries the server's body or any retry date in its text.
func requireLiveBlobThrottle(t *testing.T, err error) *hubclient.BlobThrottleError {
	t.Helper()
	var typed *hubclient.BlobThrottleError
	if !errors.Is(err, hubclient.ErrBlobThrottled) || !errors.As(err, &typed) {
		t.Fatalf("error = %v, want a typed throttle refusal", err)
	}
	if err.Error() != hubclient.ErrBlobThrottled.Error() {
		t.Fatalf("throttle text %q is not the fixed static text", err.Error())
	}
	if typed.RetryAfter <= 0 {
		t.Fatalf("throttle wait = %v, want a positive wait", typed.RetryAfter)
	}
	return typed
}

func loadLiveBlobSidecar(t *testing.T, path string) liveBlobRetry {
	t.Helper()
	var rec liveBlobRetry
	if err := json.Unmarshal(readLiveBlobFile(t, path), &rec); err != nil {
		t.Fatalf("sidecar is not JSON: %v", err)
	}
	return rec
}

func TestLiveBlobBackoffIsBoundedExponentialWithServerFloor(t *testing.T) {
	cases := []struct {
		name     string
		attempts int
		server   time.Duration
		want     time.Duration
	}{
		{"first refusal at the default floor", 1, time.Minute, time.Minute},
		{"server floor above the base", 1, 5 * time.Minute, 5 * time.Minute},
		{"server value below the base does not shorten it", 1, time.Second, time.Minute},
		{"second consecutive refusal doubles", 2, time.Minute, 2 * time.Minute},
		{"third consecutive refusal doubles again", 3, time.Minute, 4 * time.Minute},
		{"server ceiling is the largest wait", 1, time.Hour, time.Hour},
		{"capped at one hour", 9, time.Minute, time.Hour},
		{"huge attempt count does not overflow", 1 << 30, time.Minute, time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveBlobBackoff(tc.attempts, tc.server); got != tc.want {
				t.Fatalf("liveBlobBackoff(%d, %v) = %v, want %v", tc.attempts, tc.server, got, tc.want)
			}
		})
	}
}

// A 429 charges the one request it refused, and then the cursor waits. While the
// record is pending, no request leaves and no budget is reserved, even after a restart.
func TestScheduledBlobThrottleChargesOnceThenWaitsWithoutHTTP(t *testing.T) {
	f := newLiveHTTPFixture(t)
	trace := &liveBlobRecordingTransport{}
	throttle := &liveBlobThrottleTransport{trace: trace, match: liveBlobPartPUT, refuse: 1, retryAfter: "60"}
	clock := schedT0
	worker, store := liveBlobThrottleWorker(f, &clock, throttle)
	path := filepath.Join(t.TempDir(), "pending.json")
	payload := bytes.Repeat([]byte("t"), 40<<10)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := liveBlobDigest(payload)
	cursorPath := store.stepCursorPath(liveBlobBackoffKind, digest)
	retryPath := liveBlobRetryPath(cursorPath)
	budgetPath := worker.budget().Path
	var charged int64

	initUnit := runLiveBlobUnit(t, f, worker, store, trace, path)
	charged += initUnit.spent
	if initUnit.err != errUnitYield || initUnit.sent != 1 {
		t.Fatalf("init unit = err %v sent %d", initUnit.err, initUnit.sent)
	}
	cursorBefore := readLiveBlobFile(t, cursorPath)

	throttled := runLiveBlobUnit(t, f, worker, store, trace, path)
	charged += throttled.spent
	typed := requireLiveBlobThrottle(t, throttled.err)
	if throttled.sent != 1 || typed.RetryAfter != time.Minute {
		t.Fatalf("throttled unit sent %d and waits %v, want one request and a 60s wait", throttled.sent, typed.RetryAfter)
	}
	if len(throttle.refused) != 1 || throttled.spent != int64(len(throttle.refused[0].body)) {
		t.Fatalf("throttled charge %d != refused body %d", throttled.spent, len(throttle.refused[0].body))
	}
	if !bytes.Equal(readLiveBlobFile(t, cursorPath), cursorBefore) {
		t.Fatal("a 429 changed the upload cursor")
	}
	rec := loadLiveBlobSidecar(t, retryPath)
	if rec.Version != liveBlobRetryVersion || rec.Digest != digest || rec.Attempts != 1 || !rec.NotBefore.Equal(clock.Add(time.Minute)) {
		t.Fatalf("retry record = %+v, want one attempt waiting 60s from %v", rec, clock)
	}

	budgetWaiting := readLiveBlobFile(t, budgetPath)
	wire := len(trace.requests)
	for range 2 {
		u := runLiveBlobUnit(t, f, worker, store, trace, path)
		if u.sent != 0 || u.spent != 0 {
			t.Fatalf("waiting unit sent %d and reserved %d", u.sent, u.spent)
		}
		if waited := requireLiveBlobThrottle(t, u.err); waited.RetryAfter != rec.NotBefore.Sub(clock) {
			t.Fatalf("waiting unit reports %v, want the remaining %v", waited.RetryAfter, rec.NotBefore.Sub(clock))
		}
	}
	restarted, restartedStore := liveBlobThrottleWorker(f, &clock, throttle)
	if u := runLiveBlobUnit(t, f, restarted, restartedStore, trace, path); u.sent != 0 || u.spent != 0 {
		t.Fatalf("restarted worker sent %d requests, reserved %d bytes before NotBefore", u.sent, u.spent)
	} else {
		requireLiveBlobThrottle(t, u.err)
	}
	clock = rec.NotBefore.Add(-time.Nanosecond)
	if u := runLiveBlobUnit(t, f, worker, store, trace, path); u.sent != 0 {
		t.Fatal("request sent one nanosecond before NotBefore")
	} else {
		requireLiveBlobThrottle(t, u.err)
	}
	if len(trace.requests) != wire || !bytes.Equal(readLiveBlobFile(t, budgetPath), budgetWaiting) {
		t.Fatal("waiting consumed quota or HTTP")
	}

	clock = rec.NotBefore
	retry := runLiveBlobUnit(t, f, worker, store, trace, path)
	charged += retry.spent
	if retry.sent != 1 {
		t.Fatalf("retry unit sent %d requests, want exactly one", retry.sent)
	}
	resent := trace.requests[len(trace.requests)-1]
	refused := throttle.refused[0]
	if resent.method != refused.method || resent.path != refused.path || !bytes.Equal(resent.body, refused.body) {
		t.Fatal("retry is not the exact refused request")
	}
	if retry.spent != int64(len(resent.body)) {
		t.Fatalf("retry charged %d for %d bytes", retry.spent, len(resent.body))
	}
	if _, err := os.Stat(retryPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry record survived a successful request: %v", err)
	}

	got := retry.got
	for step := 0; step < 20 && got == ""; step++ {
		u := runLiveBlobUnit(t, f, worker, store, trace, path)
		charged += u.spent
		if u.err == ErrLiveBudget {
			clock = clock.Add(time.Hour)
			continue
		}
		if u.err != nil && u.err != errUnitYield {
			t.Fatalf("finishing upload: %v", u.err)
		}
		got = u.got
	}
	if got != digest || !bytes.Equal(f.cas(got), payload) {
		t.Fatal("throttled upload did not finish with the original bytes")
	}
	var wireBytes int64
	partPUTs := map[string]int{}
	for _, q := range trace.requests {
		wireBytes += int64(len(q.body))
		if q.method == http.MethodPut {
			partPUTs[q.path]++
		}
	}
	if charged != wireBytes {
		t.Fatalf("charged %d bytes for %d sent, refused attempt must be charged exactly once", charged, wireBytes)
	}
	if got := partPUTs[refused.path]; got != 2 {
		t.Fatalf("refused part %s was sent %d times, want the refusal and one retry", refused.path, got)
	}
	for p, count := range partPUTs {
		if p != refused.path && count != 1 {
			t.Fatalf("accepted part %s was sent %d times", p, count)
		}
	}
}

// Each consecutive refusal lengthens the wait, and the Hub's Retry-After is honored.
func TestScheduledBlobRepeatedThrottleBacksOff(t *testing.T) {
	f := newLiveHTTPFixture(t)
	trace := &liveBlobRecordingTransport{}
	throttle := &liveBlobThrottleTransport{trace: trace, match: liveBlobPartPUT, refuse: 2, retryAfter: "60"}
	clock := schedT0
	worker, store := liveBlobThrottleWorker(f, &clock, throttle)
	path := filepath.Join(t.TempDir(), "pending.json")
	payload := bytes.Repeat([]byte("r"), 40<<10)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	retryPath := liveBlobRetryPath(store.stepCursorPath(liveBlobBackoffKind, liveBlobDigest(payload)))
	runLiveBlobUnit(t, f, worker, store, trace, path) // init

	if u := runLiveBlobUnit(t, f, worker, store, trace, path); u.sent != 1 {
		t.Fatalf("first refusal sent %d requests", u.sent)
	} else {
		requireLiveBlobThrottle(t, u.err)
	}
	first := loadLiveBlobSidecar(t, retryPath)
	clock = first.NotBefore
	if u := runLiveBlobUnit(t, f, worker, store, trace, path); u.sent != 1 {
		t.Fatalf("second refusal sent %d requests", u.sent)
	} else {
		requireLiveBlobThrottle(t, u.err)
	}
	second := loadLiveBlobSidecar(t, retryPath)
	if second.Attempts != 2 || !second.NotBefore.Equal(clock.Add(2*time.Minute)) {
		t.Fatalf("second record = %+v, want two attempts and a 120s wait", second)
	}
}

// A 429 on init waits before the local seal hash. The waiting upload performs no
// hash preparation and sends nothing.
func TestScheduledBlobThrottledInitWaitsBeforeSealHash(t *testing.T) {
	f := newLiveHTTPFixture(t)
	trace := &liveBlobRecordingTransport{}
	throttle := &liveBlobThrottleTransport{trace: trace, match: liveBlobInitPOST, refuse: 1, retryAfter: "60"}
	clock := schedT0
	worker, store := liveBlobThrottleWorker(f, &clock, throttle)
	path := filepath.Join(t.TempDir(), "pending.json")
	payload := bytes.Repeat([]byte("i"), 8<<10)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	var prepared atomic.Int32
	prepare := store.prepareFile
	store.prepareFile = func(ctx context.Context, p, d string, size int64) (*hubclient.FrozenBlobProof, error) {
		prepared.Add(1)
		return prepare(ctx, p, d, size)
	}
	if u := runLiveBlobUnit(t, f, worker, store, trace, path); u.sent != 1 {
		t.Fatalf("refused init sent %d requests", u.sent)
	} else {
		requireLiveBlobThrottle(t, u.err)
	}
	before := prepared.Load()
	for range 2 {
		u := runLiveBlobUnit(t, f, worker, store, trace, path)
		if u.sent != 0 || u.spent != 0 {
			t.Fatalf("waiting init sent %d requests", u.sent)
		}
		requireLiveBlobThrottle(t, u.err)
	}
	if prepared.Load() != before {
		t.Fatal("a waiting init still hashed the frozen file")
	}
	clock = clock.Add(time.Minute)
	if u := runLiveBlobUnit(t, f, worker, store, trace, path); u.sent != 1 {
		t.Fatalf("init after the wait sent %d requests", u.sent)
	}
	if len(throttle.refused) != 1 || !bytes.Equal(trace.requests[len(trace.requests)-1].body, throttle.refused[0].body) {
		t.Fatal("init retry body differs from the refused init")
	}
}

// One object in backoff does not stop another object's upload.
func TestScheduledBlobThrottleLeavesOtherObjectsRunnable(t *testing.T) {
	f := newLiveHTTPFixture(t)
	trace := &liveBlobRecordingTransport{}
	throttle := &liveBlobThrottleTransport{trace: trace, match: liveBlobPartPUT, refuse: 1, retryAfter: "60"}
	clock := schedT0
	worker, store := liveBlobThrottleWorker(f, &clock, throttle)
	dir := t.TempDir()
	a := filepath.Join(dir, "a.json")
	b := filepath.Join(dir, "b.json")
	if err := os.WriteFile(a, bytes.Repeat([]byte("a"), 40<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, bytes.Repeat([]byte("b"), 40<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	runLiveBlobUnit(t, f, worker, store, trace, a)
	if u := runLiveBlobUnit(t, f, worker, store, trace, a); u.sent != 1 {
		t.Fatalf("object A refusal sent %d requests", u.sent)
	} else {
		requireLiveBlobThrottle(t, u.err)
	}
	other := runLiveBlobUnit(t, f, worker, store, trace, b)
	if other.sent != 1 || other.spent == 0 {
		t.Fatalf("object B was blocked by A's backoff: sent %d spent %d", other.sent, other.spent)
	}
}

// A cancelled context stops before the local file is read, a record is written, or
// a request is charged.
func TestScheduledBlobCancelledContextDoesNoIO(t *testing.T) {
	f := newLiveHTTPFixture(t)
	trace := &liveBlobRecordingTransport{}
	clock := schedT0
	worker, store := liveBlobThrottleWorker(f, &clock, trace)
	path := filepath.Join(t.TempDir(), "pending.json")
	payload := []byte("cancelled")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	var got error
	flow := liveFlow{channel: "delta", run: func(context.Context, *liveTurn) error {
		_, got = store.PutFile(ctx, liveBlobBackoffKind, path)
		return got
	}}
	_, _ = worker.runUnit(f.ctx, schedTurns(f.copy.LineageID)[0], liveFlowID{f.copy.LineageID, "delta"}, flow)
	if !errors.Is(got, context.Canceled) {
		t.Fatalf("cancelled PutFile error = %v", got)
	}
	cursorPath := store.stepCursorPath(liveBlobBackoffKind, liveBlobDigest(payload))
	for _, p := range []string{cursorPath, liveBlobRetryPath(cursorPath)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cancelled upload wrote %s: %v", filepath.Base(p), err)
		}
	}
	if len(trace.requests) != 0 {
		t.Fatalf("cancelled upload sent %d requests", len(trace.requests))
	}
}

// A corrupt, unsupported or foreign record fails closed. No request is sent, and
// the bad file is left in place for diagnosis.
func TestScheduledBlobCorruptRetryRecordFailsClosed(t *testing.T) {
	payload := []byte("fail-closed")
	digest := liveBlobDigest(payload)
	other := liveBlobDigest([]byte("another object"))
	cases := map[string]string{
		"garbage":        "{not json",
		"unknown format": `{"version":2,"digest":"` + digest + `","notBefore":"2026-11-06T10:00:00Z","attempts":1}`,
		"other object":   `{"version":1,"digest":"` + other + `","notBefore":"2026-11-06T10:00:00Z","attempts":1}`,
		"no attempts":    `{"version":1,"digest":"` + digest + `","notBefore":"2026-11-06T10:00:00Z","attempts":0}`,
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			f := newLiveHTTPFixture(t)
			trace := &liveBlobRecordingTransport{}
			clock := schedT0
			worker, store := liveBlobThrottleWorker(f, &clock, trace)
			path := filepath.Join(t.TempDir(), "pending.json")
			if err := os.WriteFile(path, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			retryPath := liveBlobRetryPath(store.stepCursorPath(liveBlobBackoffKind, digest))
			if err := os.MkdirAll(filepath.Dir(retryPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(retryPath, []byte(bad), 0o600); err != nil {
				t.Fatal(err)
			}
			u := runLiveBlobUnit(t, f, worker, store, trace, path)
			if u.err == nil || u.err == errUnitYield || !errors.Is(u.err, errLiveBlobRetryInvalid) {
				t.Fatalf("corrupt record err = %v, want a fail-closed record error", u.err)
			}
			if len(trace.requests) != 0 || u.spent != 0 {
				t.Fatalf("corrupt record still sent %d requests and reserved %d bytes", len(trace.requests), u.spent)
			}
			if string(readLiveBlobFile(t, retryPath)) != bad {
				t.Fatal("corrupt record was overwritten")
			}
		})
	}
}

// A saved record loads back unchanged. Clearing is idempotent, and a missing
// record reads as no record rather than as an error.
func TestLiveBlobRetryRecordRoundTripsAndClears(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.retry.json")
	rec := liveBlobRetry{Version: liveBlobRetryVersion, Digest: liveBlobDigest([]byte("x")), NotBefore: schedT0.Add(time.Minute), Attempts: 3}
	if err := saveLiveBlobRetry(path, rec); err != nil {
		t.Fatal(err)
	}
	got, ok, err := loadLiveBlobRetry(path, rec.Digest)
	if err != nil || !ok || got.Attempts != 3 || !got.NotBefore.Equal(rec.NotBefore) {
		t.Fatalf("round trip = %+v, %v, %v", got, ok, err)
	}
	if err := clearLiveBlobRetry(path); err != nil {
		t.Fatal(err)
	}
	if err := clearLiveBlobRetry(path); err != nil {
		t.Fatalf("clearing a missing record: %v", err)
	}
	if _, ok, err := loadLiveBlobRetry(path, rec.Digest); ok || err != nil {
		t.Fatalf("missing record = ok %v err %v", ok, err)
	}
}
