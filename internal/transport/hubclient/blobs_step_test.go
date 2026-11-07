package hubclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/content"
)

const stepUploadID = "0123456789abcdef0123456789abcdef"

// stepReq is one request as the Hub received it, including its body.
type stepReq struct {
	method, path string
	body         []byte
}

// stepHub wraps the real Hub handler. It records every request body and can
// lose one response: the Hub applies the request, then the connection is
// closed before any response byte is written.
type stepHub struct {
	mu   sync.Mutex
	reqs []stepReq
	lose func(r *http.Request) bool
}

func (s *stepHub) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		s.mu.Lock()
		s.reqs = append(s.reqs, stepReq{method: r.Method, path: r.URL.Path, body: raw})
		lose := s.lose != nil && s.lose(r)
		if lose {
			s.lose = nil
		}
		s.mu.Unlock()
		if !lose {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(httptest.NewRecorder(), r)
		hj, ok := w.(http.Hijacker)
		if !ok {
			panic(http.ErrAbortHandler)
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		_ = conn.Close()
	})
}

func (s *stepHub) requests() []stepReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stepReq(nil), s.reqs...)
}

// countExact counts requests whose path equals p. Init shares its prefix with
// the completion path, so a substring match would count both.
func (s *stepHub) countExact(method, p string) int {
	n := 0
	for _, r := range s.requests() {
		if r.method == method && r.path == p {
			n++
		}
	}
	return n
}

func (s *stepHub) count(method, substr string) int {
	n := 0
	for _, r := range s.requests() {
		if r.method == method && strings.Contains(r.path, substr) {
			n++
		}
	}
	return n
}

func newStepRealHub(t *testing.T) (*blobTestHub, *stepHub) {
	t.Helper()
	log := &stepHub{}
	return newBlobTestHub(t, log.wrap), log
}

// stepFake is a scripted Hub. Without overrides it behaves like the real Hub:
// it stores parts, verifies the whole object, and returns the same protocol.
type stepFake struct {
	mu   sync.Mutex
	wire []stepWire
	// partSize, when positive, replaces the requested part size, as a Hub may.
	partSize int64
	// gone makes part and completion requests answer 404, as an expired upload does.
	gone bool
	// Overrides. Nil selects the standard behavior.
	initReply     func(raw []byte) (int, string)
	putReply      func(n int, raw []byte) (int, string)
	completeReply func() (int, string)

	sha   string
	size  int64
	count int
	parts map[int][]byte
}

type stepWire struct {
	method, path string
	header       http.Header
	body         []byte
}

func (f *stepFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wire = append(f.wire, stepWire{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: raw})
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/hub/blob-uploads":
		status, body := f.initResponse(raw)
		stepWriteJSON(w, status, body)
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/"):
		if f.gone {
			stepWriteJSON(w, http.StatusNotFound, `{"error":"上传任务不存在或已过期"}`)
			return
		}
		n, _ := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		status, body := f.putResponse(n, raw, r.Header.Get("X-Part-SHA256"))
		stepWriteJSON(w, status, body)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/complete"):
		if f.gone {
			stepWriteJSON(w, http.StatusNotFound, `{"error":"上传任务不存在或已过期"}`)
			return
		}
		status, body := f.completeResponse()
		stepWriteJSON(w, status, body)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func stepWriteJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (f *stepFake) initResponse(raw []byte) (int, string) {
	if f.initReply != nil {
		return f.initReply(raw)
	}
	var req struct {
		SHA256   string `json:"sha256"`
		Size     int64  `json:"size"`
		PartSize int64  `json:"partSize"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return http.StatusBadRequest, `{"error":"bad init"}`
	}
	part := f.partSize
	if part <= 0 {
		part = req.PartSize
	}
	if part <= 0 {
		part = content.DefaultPartSize
	}
	count := 0
	if req.Size > 0 {
		count = int((req.Size-1)/part + 1)
	}
	f.sha, f.size, f.count = req.SHA256, req.Size, count
	f.parts = map[int][]byte{}
	f.gone = false
	body, _ := json.Marshal(map[string]any{
		"uploadId": stepUploadID, "sha256": f.sha, "size": f.size, "partSize": part,
		"partCount": count, "uploadedParts": []int{}, "deduplicated": false,
		"createdAt": time.Now().UTC(), "expiresAt": time.Now().Add(time.Hour).UTC(),
	})
	return http.StatusOK, string(body)
}

func (f *stepFake) putResponse(n int, raw []byte, header string) (int, string) {
	if f.putReply != nil {
		return f.putReply(n, raw)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if header != digest || n < 1 || n > f.count {
		return http.StatusUnprocessableEntity, `{"error":"分片校验失败"}`
	}
	f.parts[n] = append([]byte(nil), raw...)
	body, _ := json.Marshal(map[string]any{"partNo": n, "sha256": digest, "size": len(raw)})
	return http.StatusOK, string(body)
}

func (f *stepFake) completeResponse() (int, string) {
	if f.completeReply != nil {
		return f.completeReply()
	}
	var all []byte
	for n := 1; n <= f.count; n++ {
		part, ok := f.parts[n]
		if !ok {
			return http.StatusConflict, `{"error":"上传分片不完整"}`
		}
		all = append(all, part...)
	}
	sum := sha256.Sum256(all)
	if hex.EncodeToString(sum[:]) != f.sha || int64(len(all)) != f.size {
		return http.StatusUnprocessableEntity, `{"error":"对象哈希校验失败，未发布"}`
	}
	body, _ := json.Marshal(map[string]any{"sha256": f.sha, "size": f.size, "deduplicated": false})
	return http.StatusOK, string(body)
}

func (f *stepFake) snapshot() []stepWire {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]stepWire(nil), f.wire...)
}

func (f *stepFake) setPartReply(reply func(n int, raw []byte) (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putReply = reply
}

func (f *stepFake) setCompleteReply(reply func() (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeReply = reply
}

func (f *stepFake) setInitReply(reply func(raw []byte) (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initReply = reply
}

func (f *stepFake) setGone(gone bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gone = gone
}

func newStepFakeClient(t *testing.T, f *stepFake) *BlobClient {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &BlobClient{HubURL: srv.URL, Token: "t"}
}

func stepPattern(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i*131 + i>>9)
	}
	return out
}

func stepJSON(t *testing.T, cur BlobUploadCursor) string {
	t.Helper()
	raw, err := json.Marshal(cur)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// stepUntilDone runs UploadStep until done and fails if no progress is made.
func stepUntilDone(t *testing.T, c *BlobClient, path string, data []byte, meta BlobMeta, cur BlobUploadCursor) BlobUploadCursor {
	t.Helper()
	digest := blobDigest(data)
	for range 100 {
		next, done, err := c.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
		if err != nil {
			t.Fatalf("step failed: %v", err)
		}
		cur = next
		if done {
			return cur
		}
	}
	t.Fatal("upload did not finish within 100 steps")
	return cur
}

func stepDownloadEqual(t *testing.T, c *BlobClient, digest string, want []byte) {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "restored.bin")
	if err := c.Download(context.Background(), digest, dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("restored %d bytes, want %d equal bytes", len(got), len(want))
	}
}

func abortStepUpload(t *testing.T, h *blobTestHub, uploadID string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, h.srv.URL+"/api/hub/blob-uploads/"+uploadID, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("abort status = %d", res.StatusCode)
	}
}

// Real Hub: each step sends exactly one request, and the object matches.

func TestUploadStepSendsExactlyOneRequestPerStep(t *testing.T) {
	hub, log := newStepRealHub(t)
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	client := blobClient(hub)

	cur := BlobUploadCursor{}
	steps := 0
	for {
		before := len(log.requests())
		next, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
		if err != nil {
			t.Fatalf("step %d: %v", steps, err)
		}
		if sent := len(log.requests()) - before; sent != 1 {
			t.Fatalf("step %d sent %d requests, want exactly 1", steps, sent)
		}
		steps++
		cur = next
		if done {
			break
		}
		if steps > 10 {
			t.Fatal("upload did not finish")
		}
	}
	if steps != 5 {
		t.Fatalf("steps = %d, want init + 3 parts + complete", steps)
	}
	if !cur.Done() {
		t.Fatalf("final cursor phase = %q, want done", cur.Phase)
	}
	before := len(log.requests())
	if _, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur); err != nil || !done {
		t.Fatalf("done cursor: done=%v err=%v", done, err)
	}
	if len(log.requests()) != before {
		t.Fatal("a done cursor sent a request")
	}
	stepDownloadEqual(t, client, digest, data)
}

func TestUploadStepTransfersEveryByte(t *testing.T) {
	hub, log := newStepRealHub(t)
	data := stepPattern(300 << 10)
	path := writeBlobPayload(t, data)
	client := blobClient(hub)
	meta := BlobMeta{Project: "/work/a", PartSize: 64 << 10}
	stepUntilDone(t, client, path, data, meta, BlobUploadCursor{})
	if puts := log.count(http.MethodPut, "/parts/"); puts != 5 {
		t.Fatalf("part PUTs = %d, want 5", puts)
	}
	stepDownloadEqual(t, client, blobDigest(data), data)
}

func TestUploadStepResumesFromSerializedCursorWithoutReinit(t *testing.T) {
	hub, log := newStepRealHub(t)
	data := []byte("resume-serial!")
	path := writeBlobPayload(t, data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	digest := blobDigest(data)

	first := blobClient(hub)
	cur, done, err := first.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil || done {
		t.Fatalf("init step: done=%v err=%v", done, err)
	}
	cur, done, err = first.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if err != nil || done {
		t.Fatalf("part step: done=%v err=%v", done, err)
	}
	saved := stepJSON(t, cur)

	// A restart is a new client that knows only the persisted cursor.
	var restored BlobUploadCursor
	if err := json.Unmarshal([]byte(saved), &restored); err != nil {
		t.Fatal(err)
	}
	if stepJSON(t, restored) != saved {
		t.Fatal("cursor JSON does not round-trip")
	}
	restarted := blobClient(hub)
	stepUntilDone(t, restarted, path, data, meta, restored)

	if inits := log.countExact(http.MethodPost, "/api/hub/blob-uploads"); inits != 1 {
		t.Fatalf("init requests = %d, want 1 across the restart", inits)
	}
	if puts := log.count(http.MethodPut, "/parts/"); puts != 4 {
		t.Fatalf("part PUTs = %d, want 4 (no part resent)", puts)
	}
	stepDownloadEqual(t, restarted, digest, data)
}

func TestUploadStepDroppedPartAckRetriesSamePart(t *testing.T) {
	hub, log := newStepRealHub(t)
	dropped := false
	log.lose = func(r *http.Request) bool {
		if !dropped && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/parts/2") {
			dropped = true
			return true
		}
		return false
	}
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	client := blobClient(hub)
	var charged []int64
	client.OnSend = func(n int64) error {
		charged = append(charged, n)
		return nil
	}

	cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	cur, _, err = client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if err != nil {
		t.Fatal(err)
	}
	before := stepJSON(t, cur)
	next, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if err == nil || done {
		t.Fatalf("lost ACK must fail: done=%v err=%v", done, err)
	}
	if stepJSON(t, next) != before {
		t.Fatalf("lost ACK advanced the cursor:\n got %s\nwant %s", stepJSON(t, next), before)
	}
	cur = stepUntilDone(t, client, path, data, meta, next)
	_ = cur

	var part2 [][]byte
	for _, r := range log.requests() {
		if r.method == http.MethodPut && strings.HasSuffix(r.path, "/parts/2") {
			part2 = append(part2, r.body)
		}
	}
	if len(part2) != 2 || !bytes.Equal(part2[0], part2[1]) {
		t.Fatalf("part 2 attempts = %d, want two identical bodies", len(part2))
	}
	wire := log.requests()
	if len(charged) != len(wire) {
		t.Fatalf("charges = %d for %d requests", len(charged), len(wire))
	}
	for i := range wire {
		if charged[i] != int64(len(wire[i].body)) {
			t.Fatalf("request %d charged %d, sent %d", i, charged[i], len(wire[i].body))
		}
	}
	stepDownloadEqual(t, client, digest, data)
}

func TestUploadStepLostCompleteAckRecoversThroughNotFoundAndDedupe(t *testing.T) {
	hub, log := newStepRealHub(t)
	dropped := false
	log.lose = func(r *http.Request) bool {
		if !dropped && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/complete") {
			dropped = true
			return true
		}
		return false
	}
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	client := blobClient(hub)

	cur := BlobUploadCursor{}
	for range 4 { // init + 3 parts
		var err error
		cur, _, err = client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
		if err != nil {
			t.Fatal(err)
		}
	}
	before := stepJSON(t, cur)
	next, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if err == nil || done {
		t.Fatalf("lost completion ACK must fail: done=%v err=%v", done, err)
	}
	if stepJSON(t, next) != before {
		t.Fatal("lost completion ACK advanced the cursor")
	}

	// The Hub already published and removed the upload, so completion answers 404.
	beforeReqs := len(log.requests())
	reset, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, next)
	if !errors.Is(err, ErrBlobUploadStale) || done {
		t.Fatalf("second completion: done=%v err=%v, want stale", done, err)
	}
	if sent := len(log.requests()) - beforeReqs; sent != 1 {
		t.Fatalf("stale step sent %d requests, want 1", sent)
	}
	if reset.Phase != blobPhaseInit || reset.UploadID != "" || reset.SHA256 != digest {
		t.Fatalf("reset cursor = %+v", reset)
	}

	// Re-init dedupes against the published object, so nothing is re-sent.
	beforeReqs = len(log.requests())
	final, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, reset)
	if err != nil || !done {
		t.Fatalf("re-init: done=%v err=%v", done, err)
	}
	if sent := len(log.requests()) - beforeReqs; sent != 1 {
		t.Fatalf("re-init sent %d requests, want 1", sent)
	}
	if puts := log.count(http.MethodPut, "/parts/"); puts != 3 {
		t.Fatalf("part PUTs = %d, want 3", puts)
	}
	if inits := log.countExact(http.MethodPost, "/api/hub/blob-uploads"); inits != 2 {
		t.Fatalf("init requests = %d, want 2", inits)
	}
	if !final.Done() {
		t.Fatal("final cursor not done")
	}
	stepDownloadEqual(t, client, digest, data)
}

func TestUploadStepStalePartAfterAbortResetsThenReinits(t *testing.T) {
	hub, log := newStepRealHub(t)
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	client := blobClient(hub)

	cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	cur, _, err = client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if err != nil {
		t.Fatal(err)
	}
	oldID := cur.UploadID
	abortStepUpload(t, hub, oldID)

	beforeReqs := len(log.requests())
	reset, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if !errors.Is(err, ErrBlobUploadStale) || done {
		t.Fatalf("part after abort: done=%v err=%v", done, err)
	}
	if sent := len(log.requests()) - beforeReqs; sent != 1 {
		t.Fatalf("stale step sent %d requests, want 1", sent)
	}
	if reset.Phase != blobPhaseInit || reset.UploadID != "" || reset.SHA256 != digest || reset.Project != meta.Project {
		t.Fatalf("reset must keep the binding and clear the upload: %+v", reset)
	}
	stepUntilDone(t, client, path, data, meta, reset)
	stepDownloadEqual(t, client, digest, data)
	if inits := log.countExact(http.MethodPost, "/api/hub/blob-uploads"); inits != 2 {
		t.Fatalf("init requests = %d, want 2 (one per upload)", inits)
	}
}

func TestUploadStepDedupeFinishesWithOnlyTheInitRequest(t *testing.T) {
	hub, log := newStepRealHub(t)
	data := []byte("already stored object")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	if _, err := blobClient(hub).Upload(context.Background(), path, meta); err != nil {
		t.Fatal(err)
	}
	client := blobClient(hub)
	var charged []int64
	client.OnSend = func(n int64) error {
		charged = append(charged, n)
		return nil
	}
	before := len(log.requests())
	cur, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil || !done {
		t.Fatalf("dedupe: done=%v err=%v", done, err)
	}
	if sent := len(log.requests()) - before; sent != 1 {
		t.Fatalf("dedupe sent %d requests, want init only", sent)
	}
	initBytes, err := meta.InitRequestSize(digest, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(charged) != 1 || charged[0] != initBytes || cur.InitBytes != initBytes {
		t.Fatalf("dedupe charged %v, cursor init %d, want init only %d", charged, cur.InitBytes, initBytes)
	}
	before = len(log.requests())
	if _, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur); err != nil || !done {
		t.Fatalf("done replay: done=%v err=%v", done, err)
	}
	if len(log.requests()) != before {
		t.Fatal("replaying a done cursor sent a request")
	}
}

func TestUploadStepEmptyObjectNeedsInitAndComplete(t *testing.T) {
	hub, log := newStepRealHub(t)
	path := writeBlobPayload(t, nil)
	meta := BlobMeta{Project: "/work/a"}
	client := blobClient(hub)
	cur := stepUntilDone(t, client, path, nil, meta, BlobUploadCursor{})
	if !cur.Done() {
		t.Fatal("empty object not done")
	}
	reqs := log.requests()
	if len(reqs) != 2 || reqs[0].path != "/api/hub/blob-uploads" || !strings.HasSuffix(reqs[1].path, "/complete") {
		t.Fatalf("empty object wire = %+v, want init then complete only", reqs)
	}
	stepDownloadEqual(t, client, blobDigest(nil), nil)
}

func TestUploadStepBudgetRefusalSendsNothingAndKeepsCursor(t *testing.T) {
	hub, log := newStepRealHub(t)
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	client := blobClient(hub)
	refuse := false
	client.OnSend = func(int64) error {
		if refuse {
			return errBudgetForTest
		}
		return nil
	}
	cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	before := stepJSON(t, cur)
	refuse = true
	beforeReqs := len(log.requests())
	next, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if !errors.Is(err, errBudgetForTest) || done {
		t.Fatalf("refusal: done=%v err=%v", done, err)
	}
	if len(log.requests()) != beforeReqs {
		t.Fatal("a refused charge still sent a request")
	}
	if stepJSON(t, next) != before {
		t.Fatal("refusal changed the cursor")
	}
	refuse = false
	stepUntilDone(t, client, path, data, meta, next)
	stepDownloadEqual(t, client, digest, data)
}

func TestUploadStepPlanHookSeesActualStateBeforeEachPart(t *testing.T) {
	hub, log := newStepRealHub(t)
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	client := blobClient(hub)
	type call struct{ init, maxUnsent int64 }
	var calls []call
	refuseSecond := true
	client.OnUploadPlan = func(initBytes, maxUnsent int64) error {
		calls = append(calls, call{initBytes, maxUnsent})
		if len(calls) == 2 && refuseSecond {
			return errBudgetForTest
		}
		return nil
	}
	cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	cur, _, err = client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if err != nil {
		t.Fatal(err)
	}
	before := stepJSON(t, cur)
	beforeReqs := len(log.requests())
	next, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if !errors.Is(err, errBudgetForTest) {
		t.Fatalf("plan refusal = %v", err)
	}
	if len(log.requests()) != beforeReqs || stepJSON(t, next) != before {
		t.Fatal("plan refusal must send nothing and keep the cursor")
	}
	refuseSecond = false
	stepUntilDone(t, client, path, data, meta, next)

	initBytes, err := meta.InitRequestSize(digest, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	// Parts 1, 2, 3 of 10 bytes at 4 per part, as the Hub reports them before each part.
	want := []call{{initBytes, 4}, {initBytes, 4}, {initBytes, 4}, {initBytes, 2}}
	if len(calls) != len(want) {
		t.Fatalf("plan calls = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("plan call %d = %+v, want %+v", i, calls[i], want[i])
		}
	}
}

func TestUploadStepPreviewMatchesWireForEveryStep(t *testing.T) {
	hub, log := newStepRealHub(t)
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	client := blobClient(hub)
	var charged []int64
	client.OnSend = func(n int64) error {
		charged = append(charged, n)
		return nil
	}
	cur := BlobUploadCursor{}
	var kinds []string
	for range 10 {
		preview, err := client.NextStepRequest(digest, int64(len(data)), meta, cur)
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, preview.Kind)
		beforeWire := len(log.requests())
		beforeCharge := len(charged)
		next, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
		if err != nil {
			t.Fatal(err)
		}
		sent := log.requests()[beforeWire:]
		if len(sent) != 1 || len(charged)-beforeCharge != 1 {
			t.Fatalf("step sent %d requests, charged %d", len(sent), len(charged)-beforeCharge)
		}
		if got := int64(len(sent[0].body)); got != preview.BodyBytes || charged[beforeCharge] != preview.BodyBytes {
			t.Fatalf("%s: preview %d, charged %d, sent %d", preview.Kind, preview.BodyBytes, charged[beforeCharge], got)
		}
		if preview.Kind == BlobStepPart && !strings.HasSuffix(sent[0].path, "/parts/"+strconv.Itoa(preview.PartNo)) {
			t.Fatalf("preview part %d, sent %s", preview.PartNo, sent[0].path)
		}
		cur = next
		if done {
			break
		}
	}
	if strings.Join(kinds, ",") != "init,part,part,part,complete" {
		t.Fatalf("kinds = %v", kinds)
	}
	after, err := client.NextStepRequest(digest, int64(len(data)), meta, cur)
	if err != nil || after.Kind != BlobStepDone || after.BodyBytes != 0 {
		t.Fatalf("done preview = %+v, %v", after, err)
	}
}

func TestBlobStepPreviewNeedsNoFileOrNetwork(t *testing.T) {
	var reqs int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs++
	}))
	defer srv.Close()
	client := &BlobClient{HubURL: srv.URL}
	digest := blobDigest([]byte("0123456789"))
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	// The cursor names a path that does not exist. The preview must not care.
	cur := BlobUploadCursor{Version: 1, Phase: blobPhaseParts, SHA256: digest, Size: 10,
		Project: "/work/a", InitBytes: 100, UploadID: stepUploadID, PartSize: 4, PartCount: 3,
		ExpiresAt: time.Now().Add(time.Hour)}
	preview, err := client.NextStepRequest(digest, 10, meta, cur)
	if err != nil || preview.Kind != BlobStepPart || preview.PartNo != 1 || preview.BodyBytes != 4 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	if reqs != 0 {
		t.Fatalf("preview sent %d requests", reqs)
	}
}

// Cursor hygiene and binding.

func TestUploadStepPartSizeHintDoesNotAlterBinding(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))
	f := &stepFake{}
	client := newStepFakeClient(t, f)
	meta4 := BlobMeta{Project: "/work/a", SessionKey: "key-a", Kind: "event-delta-scope", PartSize: 4}
	meta1000 := meta4
	meta1000.PartSize = 1000

	// The hint is part of the init request, so init previews differ.
	p4, err := client.NextStepRequest(digest, size, meta4, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	p1000, err := client.NextStepRequest(digest, size, meta1000, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if p4.BodyBytes == p1000.BodyBytes {
		t.Fatal("init preview must reflect the hint it sends")
	}

	cur, done, err := client.UploadStep(context.Background(), path, digest, size, meta4, BlobUploadCursor{})
	if err != nil || done {
		t.Fatalf("init: done=%v err=%v", done, err)
	}
	// After init, the Hub owns the part size: a different hint is not a mismatch.
	preview, err := client.NextStepRequest(digest, size, meta1000, cur)
	if err != nil || preview.Kind != BlobStepPart || preview.BodyBytes != 4 {
		t.Fatalf("preview with new hint = %+v, %v", preview, err)
	}
	// Completion succeeding on the fake proves the object hash; there is no download route.
	stepUntilDone(t, client, path, data, meta1000, cur)
	for _, w := range f.snapshot() {
		if strings.Contains(w.path, "/parts/") && len(w.body) != 4 && len(w.body) != 2 {
			t.Fatalf("part body %d bytes; server part size 4 governs", len(w.body))
		}
	}
}

func TestUploadStepHonorsServerPartSizeNotHint(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	f := &stepFake{partSize: 3}
	client := newStepFakeClient(t, f)
	var charged []int64
	client.OnSend = func(n int64) error {
		charged = append(charged, n)
		return nil
	}
	meta := BlobMeta{Project: "/work/a", PartSize: 1000}
	cur := stepUntilDone(t, client, path, data, meta, BlobUploadCursor{})
	if cur.PartSize != 3 || cur.PartCount != 4 {
		t.Fatalf("cursor part layout %d/%d, want 3/4", cur.PartSize, cur.PartCount)
	}
	var puts []int
	wire := f.snapshot()
	for _, w := range wire {
		if strings.Contains(w.path, "/parts/") {
			puts = append(puts, len(w.body))
		}
	}
	if fmt.Sprint(puts) != "[3 3 3 1]" {
		t.Fatalf("part sizes = %v, want [3 3 3 1]", puts)
	}
	if len(charged) != len(wire) {
		t.Fatalf("charges %d for %d requests", len(charged), len(wire))
	}
	for i := range wire {
		if charged[i] != int64(len(wire[i].body)) {
			t.Fatalf("request %d charged %d, sent %d", i, charged[i], len(wire[i].body))
		}
	}
	// The fake's completion verified every stored part against the object hash,
	// so reaching done proves the 3/3/3/1 layout reassembles to the frozen bytes.
	if !cur.Done() {
		t.Fatal("upload did not complete")
	}
}

func TestUploadStepAcceptsLargestLegalPartAndRejectsOversize(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}

	f := &stepFake{partSize: blobHubMaxPartBytes}
	client := newStepFakeClient(t, f)
	stepUntilDone(t, client, path, data, meta, BlobUploadCursor{})
	for _, w := range f.snapshot() {
		if strings.Contains(w.path, "/parts/") && len(w.body) != len(data) {
			t.Fatalf("64 MiB legal layout sent a %d-byte part, want the 10-byte actual part", len(w.body))
		}
	}

	huge := &stepFake{}
	huge.setInitReply(func([]byte) (int, string) {
		return http.StatusOK, stepInitBody(t, digest, map[string]any{"partSize": int64(1) << 40, "partCount": 1})
	})
	hugeClient := newStepFakeClient(t, huge)
	_, _, err := hugeClient.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if !errors.Is(err, ErrBlobResponseInvalid) {
		t.Fatalf("1 TiB part size accepted: %v", err)
	}
	for _, w := range huge.snapshot() {
		if strings.Contains(w.path, "/parts/") {
			t.Fatal("oversize layout reached part upload")
		}
	}
}

func TestBlobStepLimitsMatchHub(t *testing.T) {
	if blobHubMaxObjectBytes != content.MaxObjectSize || blobHubMaxPartBytes != content.MaxPartSize || blobHubMaxParts != content.MaxParts {
		t.Fatalf("hubclient limits %d/%d/%d drift from hub %d/%d/%d",
			blobHubMaxObjectBytes, blobHubMaxPartBytes, blobHubMaxParts,
			content.MaxObjectSize, content.MaxPartSize, content.MaxParts)
	}
}

// stepInitBody builds the init JSON for a scripted Hub, applying overrides.
func stepInitBody(t *testing.T, digest string, over map[string]any) string {
	t.Helper()
	state := map[string]any{
		"uploadId": stepUploadID, "sha256": digest, "size": 10, "partSize": 4,
		"partCount": 3, "uploadedParts": []int{}, "deduplicated": false,
	}
	for k, v := range over {
		state[k] = v
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestUploadStepRejectsMalformedInitResponsesWithoutPartRequests(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	bad := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		invalid bool
	}{
		{"empty upload id", http.StatusOK, stepInitBody(t, digest, map[string]any{"uploadId": ""}), true},
		{"path traversal id", http.StatusOK, stepInitBody(t, digest, map[string]any{"uploadId": "../../etc"}), true},
		{"uppercase id", http.StatusOK, stepInitBody(t, digest, map[string]any{"uploadId": "0123456789ABCDEF0123456789ABCDEF"}), true},
		{"zero part size", http.StatusOK, stepInitBody(t, digest, map[string]any{"partSize": 0}), true},
		{"negative part size", http.StatusOK, stepInitBody(t, digest, map[string]any{"partSize": -4}), true},
		{"1 TiB part size", http.StatusOK, stepInitBody(t, digest, map[string]any{"partSize": int64(1) << 40, "partCount": 1}), true},
		{"128 MiB part size", http.StatusOK, stepInitBody(t, digest, map[string]any{"partSize": 128 << 20, "partCount": 1}), true},
		{"part count mismatch", http.StatusOK, stepInitBody(t, digest, map[string]any{"partCount": 2}), true},
		{"huge part count", http.StatusOK, stepInitBody(t, digest, map[string]any{"partCount": int64(1) << 40}), true},
		{"stored part zero", http.StatusOK, stepInitBody(t, digest, map[string]any{"uploadedParts": []int{0}}), true},
		{"stored part beyond count", http.StatusOK, stepInitBody(t, digest, map[string]any{"uploadedParts": []int{4}}), true},
		{"hash mismatch", http.StatusOK, stepInitBody(t, digest, map[string]any{"sha256": bad}), true},
		{"size mismatch", http.StatusOK, stepInitBody(t, digest, map[string]any{"size": 11}), true},
		{"dedupe with other hash", http.StatusOK, stepInitBody(t, digest, map[string]any{"deduplicated": true, "sha256": bad}), true},
		{"not json", http.StatusOK, `not json`, true},
		{"server error", http.StatusInternalServerError, `{"error":"busy"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &stepFake{}
			f.setInitReply(func([]byte) (int, string) { return tc.status, tc.body })
			client := newStepFakeClient(t, f)
			next, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
			if err == nil || done {
				t.Fatalf("accepted malformed init: done=%v err=%v", done, err)
			}
			if tc.invalid && !errors.Is(err, ErrBlobResponseInvalid) {
				t.Fatalf("error = %v, want ErrBlobResponseInvalid", err)
			}
			if next.Phase != blobPhaseInit || next.UploadID != "" {
				t.Fatalf("cursor advanced on a bad init: %+v", next)
			}
			wire := f.snapshot()
			if len(wire) != 1 || wire[0].path != "/api/hub/blob-uploads" {
				t.Fatalf("wire = %d requests, want the init only", len(wire))
			}
		})
	}
}

func TestUploadStepAcceptsDuplicateStoredPartsByNormalizing(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	f := &stepFake{}
	f.setInitReply(func([]byte) (int, string) {
		// The override still installs the standard fake state: the object, its
		// three parts, and the two parts the Hub reports as stored.
		f.sha, f.size, f.count = digest, 10, 3
		f.parts = map[int][]byte{1: data[:4], 2: data[4:8]}
		return http.StatusOK, stepInitBody(t, digest, map[string]any{"uploadedParts": []int{2, 2, 1}})
	})
	client := newStepFakeClient(t, f)
	cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(cur.UploadedParts) != "[1 2]" {
		t.Fatalf("stored parts = %v, want normalized [1 2]", cur.UploadedParts)
	}
	f.setInitReply(nil)
	if _, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur); err != nil {
		t.Fatal(err)
	}
	var puts []string
	for _, w := range f.snapshot() {
		if strings.Contains(w.path, "/parts/") {
			puts = append(puts, w.path[strings.LastIndex(w.path, "/")+1:])
		}
	}
	if fmt.Sprint(puts) != "[3]" {
		t.Fatalf("parts sent = %v, want only the missing part 3", puts)
	}
}

func TestUploadStepMalformedPartAckRetriesSamePartWithoutAdvancing(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	part1Sum := sha256.Sum256(data[:4])
	part1 := hex.EncodeToString(part1Sum[:])
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty body", ``},
		{"wrong part number", fmt.Sprintf(`{"partNo":2,"sha256":%q,"size":4}`, part1)},
		{"wrong hash", fmt.Sprintf(`{"partNo":1,"sha256":%q,"size":4}`, strings.Repeat("b", 64))},
		{"wrong size", fmt.Sprintf(`{"partNo":1,"sha256":%q,"size":3}`, part1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &stepFake{}
			client := newStepFakeClient(t, f)
			cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
			if err != nil {
				t.Fatal(err)
			}
			before := stepJSON(t, cur)
			f.setPartReply(func(n int, raw []byte) (int, string) { return http.StatusOK, tc.body })
			next, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
			if !errors.Is(err, ErrBlobResponseInvalid) || done {
				t.Fatalf("bad ack: done=%v err=%v", done, err)
			}
			if stepJSON(t, next) != before {
				t.Fatal("bad ack advanced the cursor")
			}
			f.setPartReply(nil)
			if _, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, next); err != nil {
				t.Fatalf("retry same part: %v", err)
			}
			var part1Puts int
			for _, w := range f.snapshot() {
				if strings.HasSuffix(w.path, "/parts/1") {
					part1Puts++
				}
			}
			if part1Puts != 2 {
				t.Fatalf("part 1 PUTs = %d, want the bad attempt and the retry", part1Puts)
			}
		})
	}
}

func TestUploadStepPutStatusesOnlyProofOfAbsenceResets(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(fmt.Sprintf("stale %d", status), func(t *testing.T) {
			f := &stepFake{}
			client := newStepFakeClient(t, f)
			cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
			if err != nil {
				t.Fatal(err)
			}
			f.setPartReply(func(int, []byte) (int, string) { return status, `{"error":"上传任务不存在"}` })
			beforeReqs := len(f.snapshot())
			reset, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
			if !errors.Is(err, ErrBlobUploadStale) || done {
				t.Fatalf("status %d: done=%v err=%v", status, done, err)
			}
			if len(f.snapshot())-beforeReqs != 1 {
				t.Fatal("stale answer sent more than one request")
			}
			if reset.Phase != blobPhaseInit || reset.UploadID != "" || reset.SHA256 != digest {
				t.Fatalf("reset cursor = %+v", reset)
			}
		})
	}
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("keep %d", status), func(t *testing.T) {
			f := &stepFake{}
			client := newStepFakeClient(t, f)
			cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
			if err != nil {
				t.Fatal(err)
			}
			before := stepJSON(t, cur)
			f.setPartReply(func(int, []byte) (int, string) { return status, `{"error":"x"}` })
			next, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
			if err == nil || errors.Is(err, ErrBlobUploadStale) {
				t.Fatalf("status %d: err=%v, want a plain error", status, err)
			}
			if stepJSON(t, next) != before {
				t.Fatalf("status %d changed the cursor", status)
			}
		})
	}
}

// Conflicts at completion keep the cursor. Proven absence (404/410) resets it.
func TestUploadStepCompleteConflictsKeepCursorAndError(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprintf("conflict %d", status), func(t *testing.T) {
			f := &stepFake{}
			client := newStepFakeClient(t, f)
			cur := BlobUploadCursor{}
			var err error
			for range 4 { // init + 3 parts
				cur, _, err = client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
				if err != nil {
					t.Fatal(err)
				}
			}
			before := stepJSON(t, cur)
			f.setCompleteReply(func() (int, string) { return status, `{"error":"conflict"}` })
			next, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
			if err == nil || done {
				t.Fatalf("status %d: done=%v err=%v", status, done, err)
			}
			if errors.Is(err, ErrBlobUploadStale) {
				t.Fatalf("status %d reset the cursor: %v", status, err)
			}
			if stepJSON(t, next) != before {
				t.Fatalf("status %d changed the cursor", status)
			}
			// The fake still holds the verified parts, so the same cursor completes once the conflict clears.
			f.setCompleteReply(nil)
			final, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, next)
			if err != nil || !done || !final.Done() {
				t.Fatalf("retry after conflict: done=%v err=%v", done, err)
			}
		})
	}
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(fmt.Sprintf("gone %d", status), func(t *testing.T) {
			f := &stepFake{}
			client := newStepFakeClient(t, f)
			cur := BlobUploadCursor{}
			var err error
			for range 4 {
				cur, _, err = client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
				if err != nil {
					t.Fatal(err)
				}
			}
			f.setCompleteReply(func() (int, string) { return status, `{"error":"上传任务不存在"}` })
			beforeReqs := len(f.snapshot())
			reset, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
			if !errors.Is(err, ErrBlobUploadStale) || done {
				t.Fatalf("status %d: done=%v err=%v", status, done, err)
			}
			if len(f.snapshot())-beforeReqs != 1 || reset.Phase != blobPhaseInit || reset.UploadID != "" {
				t.Fatalf("gone reset: requests=%d cursor=%+v", len(f.snapshot())-beforeReqs, reset)
			}
		})
	}
}

func TestUploadStepLocalExpiryResetsWithoutRequest(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	f := &stepFake{}
	client := newStepFakeClient(t, f)
	cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	// A really expired cursor was created earlier, so its expiry follows creation.
	cur.CreatedAt = time.Now().Add(-2 * time.Hour)
	cur.ExpiresAt = time.Now().Add(-time.Second)
	preview, err := client.NextStepRequest(digest, int64(len(data)), meta, cur)
	if err != nil || preview.Kind != BlobStepReset || preview.BodyBytes != 0 {
		t.Fatalf("expired preview = %+v, %v", preview, err)
	}
	beforeReqs := len(f.snapshot())
	reset, done, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if !errors.Is(err, ErrBlobUploadStale) || done {
		t.Fatalf("expired: done=%v err=%v", done, err)
	}
	if len(f.snapshot()) != beforeReqs {
		t.Fatal("local expiry sent a request")
	}
	if reset.Phase != blobPhaseInit {
		t.Fatalf("expired reset phase = %q", reset.Phase)
	}
}

func TestUploadStepRespectsCancellationBeforeAnyRequest(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	f := &stepFake{}
	client := newStepFakeClient(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	next, done, err := client.UploadStep(ctx, path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if !errors.Is(err, context.Canceled) || done || next.UploadID != "" {
		t.Fatalf("cancelled: done=%v err=%v next=%+v", done, err, next)
	}
	if len(f.snapshot()) != 0 {
		t.Fatal("cancelled step sent a request")
	}
}

func TestUploadStepChecksFrozenFileBeforeInit(t *testing.T) {
	data := []byte("0123456789")
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	dir := t.TempDir()
	wrongBytes := filepath.Join(dir, "same-size")
	if err := os.WriteFile(wrongBytes, []byte("XXXXXXXXXX"), 0o600); err != nil {
		t.Fatal(err)
	}
	shorter := filepath.Join(dir, "short")
	if err := os.WriteFile(shorter, []byte("0123"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path string
		want error
	}{
		{"same size different bytes", wrongBytes, ErrBlobFileMismatch},
		{"shorter file", shorter, ErrBlobFileMismatch},
		{"directory", dir, nil},
		{"missing", filepath.Join(dir, "absent"), os.ErrNotExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &stepFake{}
			client := newStepFakeClient(t, f)
			_, _, err := client.UploadStep(context.Background(), tc.path, digest, int64(len(data)), meta, BlobUploadCursor{})
			if err == nil {
				t.Fatal("accepted a file that is not the frozen object")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if len(f.snapshot()) != 0 {
				t.Fatal("request sent for an unverified file")
			}
		})
	}
}

func TestUploadStepRefusesFileGrownAfterInit(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	f := &stepFake{}
	client := newStepFakeClient(t, f)
	cur, _, err := client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("tail")); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	before := len(f.snapshot())
	_, _, err = client.UploadStep(context.Background(), path, digest, int64(len(data)), meta, cur)
	if !errors.Is(err, ErrBlobFileMismatch) {
		t.Fatalf("grown file: %v", err)
	}
	if len(f.snapshot()) != before {
		t.Fatal("part sent from a changed file")
	}
}

func TestUploadStepRejectsCorruptCursorBeforeAnyRequest(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))
	meta := BlobMeta{Project: "/work/a", SessionKey: "key-a", Kind: "event-delta-scope", PartSize: 4}
	f := &stepFake{}
	client := newStepFakeClient(t, f)
	base, done, err := client.UploadStep(context.Background(), path, digest, size, meta, BlobUploadCursor{})
	if err != nil || done || base.Phase != blobPhaseParts {
		t.Fatalf("base init: done=%v err=%v phase=%q", done, err, base.Phase)
	}
	other := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name string
		edit func(*BlobUploadCursor)
		want error
	}{
		{"future version", func(c *BlobUploadCursor) { c.Version = 2 }, ErrBlobCursorInvalid},
		{"unknown phase", func(c *BlobUploadCursor) { c.Phase = "bogus" }, ErrBlobCursorInvalid},
		{"malformed digest", func(c *BlobUploadCursor) { c.SHA256 = "XYZ" }, ErrBlobCursorInvalid},
		{"other digest", func(c *BlobUploadCursor) { c.SHA256 = other }, ErrBlobCursorMismatch},
		{"other size", func(c *BlobUploadCursor) { c.Size = 11 }, ErrBlobCursorMismatch},
		{"other project", func(c *BlobUploadCursor) { c.Project = "/other" }, ErrBlobCursorMismatch},
		{"other session", func(c *BlobUploadCursor) { c.SessionKey = "other" }, ErrBlobCursorMismatch},
		{"other kind", func(c *BlobUploadCursor) { c.Kind = "other" }, ErrBlobCursorMismatch},
		{"zero part size", func(c *BlobUploadCursor) { c.PartSize = 0 }, ErrBlobCursorInvalid},
		{"oversize part size", func(c *BlobUploadCursor) { c.PartSize = int64(1) << 40 }, ErrBlobCursorInvalid},
		{"wrong part count", func(c *BlobUploadCursor) { c.PartCount = 2 }, ErrBlobCursorInvalid},
		{"stored part beyond count", func(c *BlobUploadCursor) { c.UploadedParts = []int{4} }, ErrBlobCursorInvalid},
		{"unsorted stored parts", func(c *BlobUploadCursor) { c.UploadedParts = []int{2, 1} }, ErrBlobCursorInvalid},
		{"duplicate stored parts", func(c *BlobUploadCursor) { c.UploadedParts = []int{1, 1} }, ErrBlobCursorInvalid},
		{"path in upload id", func(c *BlobUploadCursor) { c.UploadID = "bad/../id" }, ErrBlobCursorInvalid},
		{"empty upload id", func(c *BlobUploadCursor) { c.UploadID = "" }, ErrBlobCursorInvalid},
		{"zero init bytes", func(c *BlobUploadCursor) { c.InitBytes = 0 }, ErrBlobCursorInvalid},
		{"expiry before creation", func(c *BlobUploadCursor) {
			c.CreatedAt = time.Now()
			c.ExpiresAt = c.CreatedAt.Add(-time.Minute)
		}, ErrBlobCursorInvalid},
		{"upload state in init phase", func(c *BlobUploadCursor) { c.Phase = blobPhaseInit }, ErrBlobCursorInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur := stepClone(t, base)
			tc.edit(&cur)
			before := len(f.snapshot())
			next, done, err := client.UploadStep(context.Background(), path, digest, size, meta, cur)
			if !errors.Is(err, tc.want) || done {
				t.Fatalf("accepted corrupt cursor: done=%v err=%v", done, err)
			}
			if stepJSON(t, next) != stepJSON(t, cur) {
				t.Fatal("rejected cursor was rewritten")
			}
			if len(f.snapshot()) != before {
				t.Fatal("corrupt cursor sent a request")
			}
			if _, err := client.NextStepRequest(digest, size, meta, cur); !errors.Is(err, tc.want) {
				t.Fatalf("preview accepted corrupt cursor: %v", err)
			}
		})
	}
}

func stepClone(t *testing.T, cur BlobUploadCursor) BlobUploadCursor {
	t.Helper()
	var out BlobUploadCursor
	if err := json.Unmarshal([]byte(stepJSON(t, cur)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}
