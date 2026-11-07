package hubclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// throttleHub refuses the first `refuse` requests that match, answering HTTP 429
// with an optional Retry-After header. Every other request reaches the stepped
// fake Hub, which behaves like the real protocol.
type throttleHub struct {
	inner      *stepFake
	match      func(r *http.Request) bool
	retryAfter string

	mu      sync.Mutex
	refuse  int
	refused []stepWire
}

func (h *throttleHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	if h.refuse > 0 && h.match(r) {
		h.refuse--
		raw, _ := io.ReadAll(r.Body)
		h.refused = append(h.refused, stepWire{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: raw})
		h.mu.Unlock()
		if h.retryAfter != "" {
			w.Header().Set("Retry-After", h.retryAfter)
		}
		stepWriteJSON(w, http.StatusTooManyRequests, `{"error":"blob upload quota exceeded"}`)
		return
	}
	h.mu.Unlock()
	h.inner.ServeHTTP(w, r)
}

func (h *throttleHub) refusedWire() []stepWire {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]stepWire(nil), h.refused...)
}

func throttlePartRequest(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/")
}

func throttleInitRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/hub/blob-uploads"
}

func throttleCompleteRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/complete")
}

func newThrottleClient(t *testing.T, h *throttleHub) (*BlobClient, *[]int64) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	var charged []int64
	c := &BlobClient{HubURL: srv.URL, Token: "t", OnSend: func(n int64) error {
		charged = append(charged, n)
		return nil
	}}
	return c, &charged
}

func TestBlobThrottleErrorIsTypedAndStatic(t *testing.T) {
	short := &BlobThrottleError{RetryAfter: 2 * time.Second}
	long := &BlobThrottleError{RetryAfter: 45 * time.Minute}
	var err error = fmt.Errorf("wrapped: %w", short)
	if !errors.Is(err, ErrBlobThrottled) {
		t.Fatal("wrapped throttle error does not match ErrBlobThrottled")
	}
	var typed *BlobThrottleError
	if !errors.As(err, &typed) || typed.RetryAfter != 2*time.Second {
		t.Fatalf("typed throttle error = %+v", typed)
	}
	if short.Error() != long.Error() {
		t.Fatalf("Error depends on per-response details: %q != %q", short.Error(), long.Error())
	}
	// The fixed text may name the status code, but never the server's body.
	if strings.Contains(short.Error(), "quota") || strings.Contains(short.Error(), "Retry") {
		t.Fatalf("Error exposes a server detail: %q", short.Error())
	}
}

func TestBlobRetryAfterParsingIsBounded(t *testing.T) {
	now := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		header string
		want   time.Duration
	}{
		{"absent", "", time.Minute},
		{"blank", "   ", time.Minute},
		{"garbage", "soon", time.Minute},
		{"negative", "-5", time.Minute},
		{"zero is raised to the floor", "0", time.Second},
		{"one second", "1", time.Second},
		{"server seconds", "30", 30 * time.Second},
		{"ceiling", "3600", time.Hour},
		{"above ceiling", "86400", time.Hour},
		{"overflowing seconds", "99999999999999999999999", time.Hour},
		{"http date ahead", now.Add(10 * time.Minute).Format(http.TimeFormat), 10 * time.Minute},
		{"http date in the past", now.Add(-time.Hour).Format(http.TimeFormat), time.Second},
		{"http date beyond ceiling", now.Add(5 * time.Hour).Format(http.TimeFormat), time.Hour},
		{"unparsable date", "next tuesday", time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseBlobRetryAfter(tc.header, now); got != tc.want {
				t.Fatalf("parseBlobRetryAfter(%q) = %v, want %v", tc.header, got, tc.want)
			}
		})
	}
}

// A throttled part keeps the cursor exactly as it was. The refused attempt is
// charged once, and the step returns the typed error with the server's delay.
func TestThrottledPartStepKeepsCursorAndChargesOnce(t *testing.T) {
	hub := &throttleHub{inner: &stepFake{}, match: throttlePartRequest, refuse: 1, retryAfter: "7"}
	c, charged := newThrottleClient(t, hub)
	data := stepPattern(10)
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	cur, _, err := c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	before := stepJSON(t, cur)
	chargedBefore := len(*charged)

	next, done, err := c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	var throttled *BlobThrottleError
	if !errors.Is(err, ErrBlobThrottled) || !errors.As(err, &throttled) {
		t.Fatalf("part 1 error = %v, want a typed throttle", err)
	}
	if throttled.RetryAfter != 7*time.Second {
		t.Fatalf("RetryAfter = %v, want 7s", throttled.RetryAfter)
	}
	if done {
		t.Fatal("throttled step reported done")
	}
	if stepJSON(t, next) != before {
		t.Fatalf("throttled step changed the cursor:\n%s\n%s", before, stepJSON(t, next))
	}
	if len(hub.refusedWire()) != 1 {
		t.Fatalf("refused attempts = %d, want exactly one", len(hub.refusedWire()))
	}
	if got := (*charged)[chargedBefore:]; len(got) != 1 || got[0] != 4 {
		t.Fatalf("charges for the throttled attempt = %v, want [4]", got)
	}
}

// After the throttle, the next call sends the same part with the same bytes and
// headers. The object then finishes with the original part layout.
func TestThrottledPartRetriesTheExactRequest(t *testing.T) {
	hub := &throttleHub{inner: &stepFake{}, match: throttlePartRequest, refuse: 1, retryAfter: "7"}
	c, _ := newThrottleClient(t, hub)
	data := stepPattern(10)
	path := writeBlobPayload(t, data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	digest := blobDigest(data)
	cur, _, err := c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur); !errors.Is(err, ErrBlobThrottled) {
		t.Fatalf("expected a throttle, got %v", err)
	}
	refused := hub.refusedWire()[0]
	cur = stepUntilDone(t, c, path, data, meta, cur)
	if !cur.Done() {
		t.Fatal("upload did not finish after the throttle")
	}
	// The refused attempt never reaches the stepped Hub, so the first accepted PUT
	// to the same path is the retry.
	var retried *stepWire
	wire := hub.inner.snapshot()
	for i := range wire {
		if wire[i].method == http.MethodPut && wire[i].path == refused.path {
			retried = &wire[i]
			break
		}
	}
	if retried == nil {
		t.Fatal("retry never reached the Hub")
	}
	if retried.path != refused.path || string(retried.body) != string(refused.body) ||
		retried.header.Get("X-Part-SHA256") != refused.header.Get("X-Part-SHA256") {
		t.Fatal("retry changed the part path, bytes or digest header")
	}
}

// A refused init leaves the cursor in the init phase, bound to the same object.
func TestThrottledInitKeepsInitCursor(t *testing.T) {
	hub := &throttleHub{inner: &stepFake{}, match: throttleInitRequest, refuse: 1, retryAfter: "120"}
	c, charged := newThrottleClient(t, hub)
	data := stepPattern(10)
	path := writeBlobPayload(t, data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	digest := blobDigest(data)

	next, done, err := c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	var throttled *BlobThrottleError
	if !errors.As(err, &throttled) || throttled.RetryAfter != 2*time.Minute || done {
		t.Fatalf("init = done %v, err %v", done, err)
	}
	if next.Phase != blobPhaseInit || next.UploadID != "" || next.SHA256 != digest || next.Size != int64(len(data)) {
		t.Fatalf("throttled init left cursor %+v", next)
	}
	if len(*charged) != 1 {
		t.Fatalf("throttled init charges = %v, want one", *charged)
	}
	cur := stepUntilDone(t, c, path, data, meta, next)
	if !cur.Done() {
		t.Fatal("init did not complete after the throttle")
	}
}

// A throttled completion keeps every acknowledged part in the cursor.
func TestThrottledCompleteKeepsAcknowledgedParts(t *testing.T) {
	hub := &throttleHub{inner: &stepFake{}, match: throttleCompleteRequest, refuse: 1, retryAfter: "3"}
	c, _ := newThrottleClient(t, hub)
	data := stepPattern(8)
	path := writeBlobPayload(t, data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	digest := blobDigest(data)
	cur := BlobUploadCursor{}
	var err error
	for {
		cur, _, err = c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
		if err != nil {
			t.Fatal(err)
		}
		if nextMissingBlobPart(cur) == 0 {
			break
		}
	}
	held := append([]int(nil), cur.UploadedParts...)
	before := stepJSON(t, cur)
	next, done, err := c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if !errors.Is(err, ErrBlobThrottled) || done {
		t.Fatalf("complete = done %v, err %v", done, err)
	}
	if stepJSON(t, next) != before || len(next.UploadedParts) != len(held) {
		t.Fatalf("throttled completion changed the cursor: %s", stepJSON(t, next))
	}
	if got := stepUntilDone(t, c, path, data, meta, next); !got.Done() {
		t.Fatal("completion did not finish after the throttle")
	}
}

// Generic Upload sends at most one request per refused part. It returns the
// typed error at once instead of retrying, so a quota refusal cannot spam the Hub.
func TestGenericUploadDoesNotRetryThrottle(t *testing.T) {
	hub := &throttleHub{inner: &stepFake{}, match: throttlePartRequest, refuse: 100, retryAfter: "60"}
	c, charged := newThrottleClient(t, hub)
	c.Attempts = 3
	data := stepPattern(10)
	path := writeBlobPayload(t, data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	_, err := c.Upload(context.Background(), path, meta)
	if !errors.Is(err, ErrBlobThrottled) {
		t.Fatalf("Upload error = %v, want ErrBlobThrottled", err)
	}
	if n := len(hub.refusedWire()); n != 1 {
		t.Fatalf("throttled part attempts = %d, want exactly one", n)
	}
	// Init is charged, then the single refused part is charged once.
	if len(*charged) != 2 || (*charged)[1] != 4 {
		t.Fatalf("charges = %v, want init and one part", *charged)
	}
}

// Context cancellation before the throttle applies still wins: no request, no charge.
func TestThrottleWaitDoesNotHideCancellation(t *testing.T) {
	hub := &throttleHub{inner: &stepFake{}, match: throttlePartRequest, refuse: 1}
	c, charged := newThrottleClient(t, hub)
	data := stepPattern(10)
	path := writeBlobPayload(t, data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	digest := blobDigest(data)
	cur, _, err := c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	chargedBefore := len(*charged)
	if _, _, err := c.UploadStep(ctx, path, digest, int64(len(data)), meta, cur); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled step error = %v", err)
	}
	if len(*charged) != chargedBefore || len(hub.refusedWire()) != 0 {
		t.Fatal("cancelled step sent or charged a request")
	}
}
