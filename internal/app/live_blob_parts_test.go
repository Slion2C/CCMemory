package app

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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/content"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/transport/hubclient"
)

func blobPlanCost(t *testing.T, size, part int64, meta hubclient.BlobMeta) int64 {
	t.Helper()
	meta.PartSize = part
	n, err := meta.InitRequestSize(strings.Repeat("a", 64), size)
	if err != nil {
		t.Fatal(err)
	}
	return n + min(part, size) + 2
}

func TestLiveBlobPartPlannerBoundsAndEscapedMetadata(t *testing.T) {
	meta := hubclient.BlobMeta{Project: "project", SessionKey: "session", Kind: "event-delta-scope"}
	part, err := runnerengine.PlanLiveBlobPartSize(1<<20, 1<<20, meta)
	if err != nil || part != runnerengine.LiveBlobPartTarget {
		t.Fatalf("default target = %d, %v", part, err)
	}
	// The minimum part is determined by the protocol's object/part-count bounds.
	minimum := (content.MaxObjectSize-1)/int64(content.MaxParts) + 1
	part, err = runnerengine.PlanLiveBlobPartSize(content.MaxObjectSize, 8<<20, meta)
	if err != nil || part != minimum || (content.MaxObjectSize-1)/part+1 > content.MaxParts {
		t.Fatalf("max-parts planning = %d, %v; minimum=%d", part, err, minimum)
	}
	if (content.MaxObjectSize-1)/(part-1)+1 <= content.MaxParts {
		t.Fatal("fixture must exercise the minimum part-count boundary")
	}
	tooSmall := blobPlanCost(t, content.MaxObjectSize, minimum, meta) - 1
	_, err = runnerengine.PlanLiveBlobPartSize(content.MaxObjectSize, tooSmall, meta)
	var capacity *livesync.BudgetCapacityError
	if !errors.As(err, &capacity) || capacity.Requested != tooSmall+1 || capacity.Limit != tooSmall {
		t.Fatalf("impossible max-parts capacity must be explicit: %+v (%v)", capacity, err)
	}

	meta.Project = strings.Repeat("<\"中文>\\", 40)
	initMinimum := blobPlanCost(t, 1000, 1, meta)
	limit := initMinimum + 17
	part, err = runnerengine.PlanLiveBlobPartSize(1000, limit, meta)
	if err != nil || part < 1 || part >= limit/4 || blobPlanCost(t, 1000, part, meta) > limit {
		t.Fatalf("escaped metadata must reduce the soft target: part=%d limit=%d err=%v", part, limit, err)
	}
	if blobPlanCost(t, 1000, part+1, meta) <= limit {
		t.Fatal("planner did not choose the largest feasible part below its soft target")
	}
	_, err = runnerengine.PlanLiveBlobPartSize(1000, initMinimum-1, meta)
	if !errors.As(err, &capacity) || capacity.Requested != initMinimum {
		t.Fatalf("escaped init overhead was not counted exactly: %+v (%v)", capacity, err)
	}
}

func TestLiveBlobPartPlannerZeroAndInvalidSizes(t *testing.T) {
	meta := hubclient.BlobMeta{Project: "p", SessionKey: "k", Kind: "event-delta-scope"}
	limit := blobPlanCost(t, 0, 1, meta)
	part, err := runnerengine.PlanLiveBlobPartSize(0, limit, meta)
	if err != nil || part < 1 || blobPlanCost(t, 0, part, meta) > limit {
		t.Fatalf("empty object must allow init+complete without a payload: %d, %v", part, err)
	}
	for _, tc := range []struct{ size, capacity int64 }{{-1, 1024}, {content.MaxObjectSize + 1, 1024}, {1, -1}} {
		if _, err := runnerengine.PlanLiveBlobPartSize(tc.size, tc.capacity, meta); err == nil {
			t.Fatalf("invalid planner input accepted: %+v", tc)
		}
	}
}

func TestLiveBlobPartDedupeProbePreservesInitOnlyCASAndBlocksMissingPayload(t *testing.T) {
	for _, alreadyStored := range []bool{true, false} {
		t.Run(fmt.Sprintf("already-stored=%t", alreadyStored), func(t *testing.T) {
			f := newLiveHTTPFixture(t)
			payload := bytes.Repeat([]byte("d"), 3<<20)
			path := filepath.Join(t.TempDir(), "dependency")
			if err := os.WriteFile(path, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			trace := &liveBlobRecordingTransport{}
			client := liveBlobHTTPClient(f, trace)
			sessionKey := "device:" + f.runtime.DeviceID + ":" + f.copy.NativeKey
			meta := hubclient.BlobMeta{Project: client.Project, SessionKey: sessionKey, Kind: "event-delta-dep", PartSize: 1 << 20}
			sum := sha256.Sum256(payload)
			expected := hex.EncodeToString(sum[:])
			if alreadyStored {
				if got, err := client.Upload(f.ctx, path, meta); err != nil || got != expected {
					t.Fatalf("arranging completed CAS object = %s, %v", got, err)
				}
			}
			minimum, err := runnerengine.MinimumLiveBlobPart(int64(len(payload)))
			if err != nil {
				t.Fatal(err)
			}
			meta.PartSize = minimum
			initBytes, err := meta.InitRequestSize(expected, int64(len(payload)))
			if err != nil {
				t.Fatal(err)
			}
			capacity := initBytes + 1 // init fits, but even one legal new part cannot
			budget := livesync.BudgetStore{Path: filepath.Join(t.TempDir(), "budget.json")}
			now := time.Date(2026, 11, 5, 11, 0, 0, 0, time.UTC)
			var charged int64
			client.OnSend = func(n int64) error {
				ok, err := budget.Reserve(now, n, capacity, time.Hour)
				if err != nil {
					return err
				}
				if !ok {
					return runnerengine.ErrLiveBudget
				}
				charged += n
				return nil
			}
			store := &runnerengine.LiveBlobStore{Client: client, SessionKey: sessionKey, Capacity: capacity}
			if _, err := store.PlanMeta(meta.Kind, int64(len(payload))); !errors.Is(err, livesync.ErrBudgetRequestTooLarge) {
				t.Fatalf("new-upload planner should remain conservative: %v", err)
			}
			before := len(trace.requests)
			got, err := store.PutFile(f.ctx, meta.Kind, path)
			if alreadyStored {
				if err != nil || got != expected || !bytes.Equal(f.cas(got), payload) {
					t.Fatalf("init-only CAS dedupe was falsely blocked: %s, %v", got, err)
				}
			} else {
				var fixed *livesync.BudgetCapacityError
				if !errors.As(err, &fixed) || fixed.Requested != initBytes+minimum+2 || fixed.Limit != capacity || got != "" {
					t.Fatalf("missing payload must still be refused by actual plan: %+v (%v)", fixed, err)
				}
			}
			if len(trace.requests) != before+1 || trace.requests[before].path != "/api/hub/blob-uploads" || charged != initBytes || int64(len(trace.requests[before].body)) != initBytes {
				t.Fatalf("probe must send/charge only exact init: requests=%d charged=%d init=%d", len(trace.requests)-before, charged, initBytes)
			}
		})
	}
}

func TestLiveBlobPartPlannerRefusesBeforeNetworkInit(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "must not reach the network", http.StatusInternalServerError)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := &runnerengine.LiveBlobStore{Client: &hubclient.BlobClient{HubURL: server.URL, Project: "<escaped>"}, SessionKey: "session", Capacity: 1}
	if _, err := store.PutFile(context.Background(), "event-delta-scope", path); !errors.Is(err, livesync.ErrBudgetRequestTooLarge) {
		t.Fatalf("pre-init capacity refusal = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("an impossible new upload sent init before the planner rejected it")
	}
}

type liveBlobWireRequest struct {
	method, path string
	body         []byte
}

type liveBlobRecordingTransport struct {
	requests []liveBlobWireRequest
}

func (r *liveBlobRecordingTransport) RoundTrip(q *http.Request) (*http.Response, error) {
	if q.GetBody == nil {
		return nil, fmt.Errorf("test request has no replayable body")
	}
	copy, err := q.GetBody()
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(copy)
	_ = copy.Close()
	if err != nil {
		return nil, err
	}
	r.requests = append(r.requests, liveBlobWireRequest{q.Method, q.URL.Path, raw})
	return http.DefaultTransport.RoundTrip(q)
}

func liveBlobHTTPClient(f *liveHTTPFixture, trace *liveBlobRecordingTransport) *hubclient.BlobClient {
	return &hubclient.BlobClient{
		HubURL: f.client.HubURL, Token: f.token, LineageID: f.copy.LineageID, CopyID: f.copy.ID,
		Project: f.item.RepoKey, Attempts: 1, HTTPClient: &http.Client{Transport: trace},
	}
}

func TestLiveBlobPartsResumeAcrossBudgetWindowsOverRealHTTP(t *testing.T) {
	f := newLiveHTTPFixture(t)
	const capacity int64 = 1024
	payload := bytes.Repeat([]byte("s"), 6*256-19)
	path := filepath.Join(t.TempDir(), "scope")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	trace := &liveBlobRecordingTransport{}
	client := liveBlobHTTPClient(f, trace)
	budget := livesync.BudgetStore{Path: filepath.Join(t.TempDir(), "budget.json")}
	now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	var charged int64
	client.OnSend = func(n int64) error {
		ok, err := budget.Reserve(now, n, capacity, time.Hour)
		if err != nil {
			return err
		}
		if !ok {
			return runnerengine.ErrLiveBudget
		}
		charged += n
		return nil
	}
	store := &runnerengine.LiveBlobStore{Client: client, SessionKey: "device:" + f.runtime.DeviceID + ":" + f.copy.NativeKey, Capacity: capacity}
	meta, err := store.PlanMeta("event-delta-scope", int64(len(payload)))
	if err != nil || meta.PartSize != 256 {
		t.Fatalf("window fixture part plan = %+v, %v", meta, err)
	}
	completedWindow := -1
	var digest string
	for window := 0; window < 4; window++ {
		if window > 0 {
			now = now.Add(time.Hour)
		}
		digest, err = store.PutFile(f.ctx, "event-delta-scope", path)
		var usage struct {
			Used int64 `json:"used"`
		}
		raw, readErr := os.ReadFile(budget.Path)
		if readErr != nil || json.Unmarshal(raw, &usage) != nil || usage.Used > capacity {
			t.Fatalf("window %d usage = %s (%v)", window, raw, readErr)
		}
		if err == nil {
			completedWindow = window
			break
		}
		if !errors.Is(err, runnerengine.ErrLiveBudget) {
			t.Fatalf("window %d must pause only on remaining budget: %v", window, err)
		}
	}
	if completedWindow < 2 || completedWindow > 3 {
		t.Fatalf("upload must make bounded progress over 3-4 windows, completed=%d err=%v", completedWindow, err)
	}
	sum := sha256.Sum256(payload)
	if digest != hex.EncodeToString(sum[:]) || !bytes.Equal(f.cas(digest), payload) {
		t.Fatal("resumed object did not reach the real CAS with its original digest/bytes")
	}
	parts := map[string]int{}
	var sent int64
	completes := 0
	for _, q := range trace.requests {
		sent += int64(len(q.body))
		if q.method == http.MethodPut {
			parts[q.path]++
			if len(q.body) > int(meta.PartSize) {
				t.Fatal("wire payload ignored the planned part cap")
			}
		}
		if strings.HasSuffix(q.path, "/complete") {
			completes++
			if string(q.body) != "{}" {
				t.Fatal("completion body changed")
			}
		}
	}
	if len(parts) != 6 || completes != 1 || charged != sent {
		t.Fatalf("resume/wire accounting mismatch: unique parts=%d complete=%d charged=%d sent=%d", len(parts), completes, charged, sent)
	}
	for path, count := range parts {
		if count != 1 {
			t.Fatalf("already accepted part %s was resent %d times", path, count)
		}
	}
	// A completed object is a dedupe hit: a new window pays only its real init.
	now = now.Add(time.Hour)
	before := len(trace.requests)
	if got, err := store.PutFile(f.ctx, "event-delta-scope", path); err != nil || got != digest {
		t.Fatalf("dedupe = %s, %v", got, err)
	}
	if len(trace.requests) != before+1 || trace.requests[before].path != "/api/hub/blob-uploads" {
		t.Fatal("CAS dedupe sent a part or complete request")
	}
}

func TestLiveBlobPartsRespectOldResumeStateAndCompletedParts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		oldPart   int64
		allStored bool
	}{
		{"part-fits-but-init-plus-part-does-not", 900, false},
		{"part-alone-exceeds-capacity", 2048, false},
		{"all-parts-stored-can-complete", 900, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLiveHTTPFixture(t)
			const capacity int64 = 1024
			payload := bytes.Repeat([]byte("x"), int(2*tc.oldPart))
			path := filepath.Join(t.TempDir(), "scope")
			if err := os.WriteFile(path, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			trace := &liveBlobRecordingTransport{}
			client := liveBlobHTTPClient(f, trace)
			sessionKey := "device:" + f.runtime.DeviceID + ":" + f.copy.NativeKey
			meta := hubclient.BlobMeta{Project: client.Project, SessionKey: sessionKey, Kind: "event-delta-scope", PartSize: tc.oldPart}
			stop := errors.New("synthetic upload pause")
			initSent := false
			client.OnSend = func(n int64) error {
				if !initSent {
					initSent = true
					return nil
				}
				if !tc.allStored || n == 2 {
					return stop
				}
				return nil
			}
			if _, err := client.Upload(f.ctx, path, meta); !errors.Is(err, stop) {
				t.Fatalf("failed to arrange the old pending upload: %v", err)
			}
			// A new process/config asks for small parts, but the real liveHub must
			// retain its old state. The hook checks that state before any PUT.
			client.OnSend = func(n int64) error {
				if n > capacity {
					return &livesync.BudgetCapacityError{Requested: n, Limit: capacity}
				}
				return nil
			}
			store := &runnerengine.LiveBlobStore{Client: client, SessionKey: sessionKey, Capacity: capacity}
			before := len(trace.requests)
			digest, err := store.PutFile(f.ctx, meta.Kind, path)
			if tc.allStored {
				if err != nil || !bytes.Equal(f.cas(digest), payload) {
					t.Fatalf("stored parts should need only init+complete: %s, %v", digest, err)
				}
				if len(trace.requests) != before+2 || !strings.HasSuffix(trace.requests[before+1].path, "/complete") {
					t.Fatal("completion resent already stored parts")
				}
			} else {
				var limit *livesync.BudgetCapacityError
				if !errors.As(err, &limit) || limit.Requested <= capacity || limit.Limit != capacity {
					t.Fatalf("old upload needs a fixed combined-capacity refusal: %+v (%v)", limit, err)
				}
				if len(trace.requests) != before+1 || trace.requests[before].method != http.MethodPost {
					t.Fatal("old incompatible parts were sent, changed or aborted")
				}
				// Raising capacity resumes the SAME old upload: one old-sized
				// request per part, never resegmented offsets or an implicit abort.
				client.OnSend = nil
				if digest, err = client.Upload(f.ctx, path, meta); err != nil || !bytes.Equal(f.cas(digest), payload) {
					t.Fatalf("unchanged old upload did not remain resumable: %v", err)
				}
				puts := 0
				for _, q := range trace.requests[before+1:] {
					if q.method == http.MethodPut {
						puts++
						if int64(len(q.body)) != tc.oldPart {
							t.Fatal("resumed old part size/offsets were silently changed")
						}
					}
				}
				if puts != 2 {
					t.Fatalf("old upload should retain two original parts, got %d", puts)
				}
			}
			for _, q := range trace.requests {
				if q.method == http.MethodDelete {
					t.Fatal("capacity change must not automatically abort the old upload")
				}
			}
		})
	}
}
