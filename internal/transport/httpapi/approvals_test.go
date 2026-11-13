package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"agentrepo/internal/sessions"
)

// approvalServer wires a real execution view and the SQLite-backed approval store
// so the handlers run their production permission checks.
func approvalServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	t.Cleanup(cleanup)
	srv.Executions = sessions.NewExecutions(st)
	srv.Approvals = st
	token := pairBlobDevice(t, srv, "dev_approval01", []string{"*"})
	control := dialRunner(t, srv, token)
	t.Cleanup(func() { control.CloseNow() })
	r := sessions.RunView{ID: "approval-run", DeviceID: "dev_approval01", RuntimeID: "rt-dev_approval01", NativeKey: "claude:approval"}
	e, err := srv.Executions.Apply(context.Background(), "approval", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	return srv, token, loginAdmin(t, srv)
}

func approvalBody(revision int64, expires time.Time) map[string]any {
	return map[string]any{
		"id": "approval-1", "revision": revision, "action": "command",
		"title": "运行 npm test", "detail": "npm test -- --runInBand",
		"reason": "需要执行测试", "options": []string{"allow_once", "deny"},
		"expiresAt": expires.UTC().Format(time.RFC3339Nano),
	}
}

func TestApprovalRequiresExplicitHumanDecision(t *testing.T) {
	srv, deviceToken, admin := approvalServer(t)
	expires := time.Now().UTC().Add(5 * time.Minute)

	// The Runner creates the prompt. Identity fields come from the run, not the body.
	rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, mustJSON(t, approvalBody(1, expires)), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created sessions.ApprovalRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.State != sessions.ApprovalPending || created.DeviceID != "dev_approval01" || created.Digest == "" {
		t.Fatalf("created = %+v", created)
	}

	// The device that owns the Run may not answer its own prompt.
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/decision", deviceToken,
		mustJSON(t, map[string]any{"revision": 1, "decision": "allow_once"}), "", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("device decision = %d %s", rec.Code, rec.Body.String())
	}

	// A browser sees the same prompt.
	rec = hubCall(t, srv, http.MethodGet, "/api/hub/executions/approval/approvals", "", "", "", headerCookie(admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	var listing struct {
		Approvals []sessions.ApprovalRequest `json:"approvals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Approvals) != 1 || listing.Approvals[0].State != sessions.ApprovalPending {
		t.Fatalf("listing = %+v", listing.Approvals)
	}

	// A stale revision is refused, so a decision cannot apply to a changed prompt.
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/decision", "",
		mustJSON(t, map[string]any{"revision": 2, "decision": "allow_once"}), "http://127.0.0.1:7433", headerCookie(admin))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale revision = %d %s", rec.Code, rec.Body.String())
	}

	// The admin answers, and the answer is recorded once.
	decide := mustJSON(t, map[string]any{"revision": 1, "decision": "allow_once", "digest": created.Digest})
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/decision", "", decide, "http://127.0.0.1:7433", headerCookie(admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("decide = %d %s", rec.Code, rec.Body.String())
	}
	var decided sessions.ApprovalRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &decided); err != nil {
		t.Fatal(err)
	}
	if decided.State != sessions.ApprovalDecided || decided.Decision != sessions.DecisionAllowOnce || decided.DecidedBy == "" {
		t.Fatalf("decided = %+v", decided)
	}

	// A repeated identical decision is idempotent.
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/decision", "", decide, "http://127.0.0.1:7433", headerCookie(admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("repeat decide = %d %s", rec.Code, rec.Body.String())
	}
	// A different decision conflicts.
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/decision", "",
		mustJSON(t, map[string]any{"revision": 1, "decision": "deny"}), "http://127.0.0.1:7433", headerCookie(admin))
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflicting decision = %d %s", rec.Code, rec.Body.String())
	}

	// The Hub cannot confirm on the phone's behalf; only the owning Runner can.
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/confirm", "",
		mustJSON(t, map[string]any{"decision": "allow_once", "consumed": true}), "http://127.0.0.1:7433", headerCookie(admin))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("browser confirm = %d %s", rec.Code, rec.Body.String())
	}
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/confirm", deviceToken,
		mustJSON(t, map[string]any{"decision": "allow_once", "consumed": true}), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("runner confirm = %d %s", rec.Code, rec.Body.String())
	}
	var confirmed sessions.ApprovalRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &confirmed); err != nil {
		t.Fatal(err)
	}
	if confirmed.State != sessions.ApprovalConfirmed || confirmed.ConfirmedAt == nil {
		t.Fatalf("confirmed = %+v", confirmed)
	}
}

func TestApprovalRejectsChangedDigestAndForeignSession(t *testing.T) {
	srv, deviceToken, admin := approvalServer(t)
	expires := time.Now().UTC().Add(5 * time.Minute)
	rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, mustJSON(t, approvalBody(1, expires)), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d", rec.Code)
	}
	// A digest for another prompt is refused before any decision is stored.
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/decision", "",
		mustJSON(t, map[string]any{"revision": 1, "decision": "allow_once", "digest": strings64ForTest()}), "http://127.0.0.1:7433", headerCookie(admin))
	if rec.Code != http.StatusConflict {
		t.Fatalf("changed digest = %d %s", rec.Code, rec.Body.String())
	}
	// The prompt cannot be answered through another session's route.
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/other/approvals/approval-1/decision", "",
		mustJSON(t, map[string]any{"revision": 1, "decision": "allow_once"}), "http://127.0.0.1:7433", headerCookie(admin))
	if rec.Code == http.StatusOK {
		t.Fatalf("foreign session answered the prompt: %s", rec.Body.String())
	}
}

func TestApprovalExpiredIsRefused(t *testing.T) {
	srv, deviceToken, admin := approvalServer(t)
	expires := time.Now().UTC().Add(2 * time.Second)
	rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, mustJSON(t, approvalBody(1, expires)), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	// A prompt that is already past its deadline cannot be created.
	past := approvalBody(2, time.Now().UTC().Add(-time.Minute))
	past["id"] = "approval-old"
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, mustJSON(t, past), "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expired create = %d %s", rec.Code, rec.Body.String())
	}
	// Let the first prompt expire and refuse its decision.
	time.Sleep(2100 * time.Millisecond)
	rec = hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals/approval-1/decision", "",
		mustJSON(t, map[string]any{"revision": 1, "decision": "allow_once"}), "http://127.0.0.1:7433", headerCookie(admin))
	if rec.Code != http.StatusGone {
		t.Fatalf("expired decision = %d %s", rec.Code, rec.Body.String())
	}
}

// A paired device may read only the prompts of the Run it owns. The execution
// view is keyed by lineage id alone, so without the ownership check any device
// could read another repository's command text.
func TestApprovalListHidesOtherDevicesPrompts(t *testing.T) {
	srv, deviceToken, admin := approvalServer(t)
	other := pairBlobDevice(t, srv, "dev_approval_other", []string{"*"})
	control := dialRunner(t, srv, other)
	defer control.CloseNow()
	rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken,
		mustJSON(t, approvalBody(1, time.Now().UTC().Add(5*time.Minute))), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	// The owner still sees its own prompt.
	if rec = hubCall(t, srv, http.MethodGet, "/api/hub/executions/approval/approvals", deviceToken, "", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("owner list = %d %s", rec.Code, rec.Body.String())
	}
	// A different paired device does not.
	if rec = hubCall(t, srv, http.MethodGet, "/api/hub/executions/approval/approvals", other, "", "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign device list = %d %s", rec.Code, rec.Body.String())
	}
	// The admin browser still sees it.
	if rec = hubCall(t, srv, http.MethodGet, "/api/hub/executions/approval/approvals", "", "", "", headerCookie(admin)); rec.Code != http.StatusOK {
		t.Fatalf("admin list = %d %s", rec.Code, rec.Body.String())
	}
}

// An expired prompt must not keep consuming the per-Run quota: otherwise a Run
// could permanently fill its cap with prompts nobody can answer.
func TestApprovalExpiredPromptDoesNotConsumeQuota(t *testing.T) {
	srv, deviceToken, admin := approvalServer(t)
	// One prompt that expires before the rest are created.
	short := approvalBody(1, time.Now().UTC().Add(2*time.Second))
	short["id"] = "approval-expiring"
	if rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, mustJSON(t, short), "", nil); rec.Code != http.StatusOK {
		t.Fatalf("create expiring = %d %s", rec.Code, rec.Body.String())
	}
	time.Sleep(2100 * time.Millisecond)

	// The cap counts live prompts only, so a full quota still fits beside it.
	for i := 0; i < sessions.MaxApprovalPerRun; i++ {
		body := approvalBody(int64(i+2), time.Now().UTC().Add(5*time.Minute))
		body["id"] = "approval-live-" + strconv.Itoa(i)
		if rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, mustJSON(t, body), "", nil); rec.Code != http.StatusOK {
			t.Fatalf("live create %d = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	// One more live prompt is over the cap.
	over := approvalBody(int64(sessions.MaxApprovalPerRun+2), time.Now().UTC().Add(5*time.Minute))
	over["id"] = "approval-over"
	if rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, mustJSON(t, over), "", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("over cap = %d %s", rec.Code, rec.Body.String())
	}
	// Listing sweeps the expired prompt out of the pending set.
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/executions/approval/approvals", "", "", "", headerCookie(admin)); rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	expired, err := srv.Approvals.Approval(context.Background(), "approval-expiring")
	if err != nil {
		t.Fatal(err)
	}
	if expired.State != sessions.ApprovalExpired {
		t.Fatalf("expired prompt state = %q", expired.State)
	}
}

// Re-uploading the identical prompt must be accepted, not answered with a
// conflict: the Hub stamps CreatedAt itself, so a retry can never be byte-equal.
func TestApprovalRetryOfSamePromptIsAccepted(t *testing.T) {
	srv, deviceToken, _ := approvalServer(t)
	body := mustJSON(t, approvalBody(1, time.Now().UTC().Add(5*time.Minute)))
	for i := 0; i < 2; i++ {
		rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, body, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("create %d = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	// A genuinely different prompt under the same id is still a conflict.
	changed := approvalBody(1, time.Now().UTC().Add(5*time.Minute))
	changed["title"] = "运行 rm -rf /"
	rec := hubCall(t, srv, http.MethodPost, "/api/hub/executions/approval/approvals", deviceToken, mustJSON(t, changed), "", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("changed prompt = %d %s", rec.Code, rec.Body.String())
	}
}

func strings64ForTest() string {
	return "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
}
