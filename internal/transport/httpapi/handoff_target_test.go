package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"agentrepo/internal/handoff"
)

func advanceToSummaryReady(t *testing.T, srv *Server, id string) (sourceToken, targetToken string, summary handoff.Summary) {
	t.Helper()
	sourceToken, targetToken = advanceToSummarizing(t, srv, id)
	upload := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+id+"/summary", sourceToken,
		mustJSON(t, map[string]any{"body": summaryBody}), "", nil)
	if upload.Code != http.StatusOK {
		t.Fatalf("upload = %d %s", upload.Code, upload.Body.String())
	}
	var digest handoff.SummaryDigest
	if err := json.Unmarshal(upload.Body.Bytes(), &digest); err != nil {
		t.Fatalf("decode digest: %v", err)
	}
	summary = handoff.Summary{
		SHA256:               digest.SHA256,
		Bytes:                digest.Bytes,
		TokensEstimated:      handoff.EstimateTokens(digest.Bytes),
		SkillVersion:         strings.Repeat("a", 64),
		RedactionRuleVersion: "redact-v1",
		RedactionCount:       2,
	}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+id, sourceToken, mustJSON(t, map[string]any{
		"action": "summary_report",
		"report": map[string]any{"role": "source", "passed": true, "summary": summary},
	}), "", nil)
	if res.Code != http.StatusOK {
		t.Fatalf("summary report = %d %s", res.Code, res.Body.String())
	}
	return sourceToken, targetToken, summary
}

func TestAdministratorConfirmsAndTargetBindsHandoff(t *testing.T) {
	srv, _ := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	_, targetToken, _ := advanceToSummaryReady(t, srv, created.ID)

	confirmed := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, "",
		`{"action":"confirm"}`, "http://127.0.0.1:7433", headerCookie(admin))
	if confirmed.Code != http.StatusOK {
		t.Fatalf("confirm = %d %s", confirmed.Code, confirmed.Body.String())
	}
	record := decodeHandoff(t, confirmed.Body.Bytes())
	if record.Status != handoff.StatusTargetCreating || record.TargetLineageID == "" {
		t.Fatalf("record = %+v", record)
	}

	// The target device can read the summary body.
	preview := hubCall(t, srv, http.MethodGet, "/api/hub/handoffs/"+created.ID+"/summary", targetToken, "", "", nil)
	if preview.Code != http.StatusOK {
		t.Fatalf("target summary = %d %s", preview.Code, preview.Body.String())
	}
	var content handoff.SummaryContent
	if err := json.Unmarshal(preview.Body.Bytes(), &content); err != nil || content.Body != summaryBody {
		t.Fatalf("content = %+v, %v", content, err)
	}

	injected := handoff.InjectionMessage(record, summaryBody)
	injectedJSON, _ := json.Marshal(injected)
	lines := []string{
		"{\"messages\":[{\"role\":\"user\",\"text\":" + string(injectedJSON) + "}]}\n",
		"{\"messages\":[{\"role\":\"assistant\",\"text\":\"已收到\"}]}\n",
	}
	head, err := handoff.HeadFromLines(lines)
	if err != nil {
		t.Fatal(err)
	}
	report := handoff.TargetReport{
		Role:   handoff.RoleTarget,
		Passed: true,
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       "thread-1",
			NativeKey:      "native-1",
			NativePath:     "/home/codex/sessions/thread-1.jsonl",
			HomeID:         "/home/codex",
			FileInstanceID: "instance-1",
			CWD:            "/work/repo",
		},
		InjectedMessage: injected,
		Lines:           lines,
		Head:            head,
		Recovered:       true,
		TurnStatus:      "completed",
	}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, targetToken, mustJSON(t, map[string]any{
		"action": "target_report",
		"report": report,
	}), "", nil)
	if res.Code != http.StatusOK {
		t.Fatalf("target report = %d %s", res.Code, res.Body.String())
	}
	ready := decodeHandoff(t, res.Body.Bytes())
	if ready.Status != handoff.StatusReady || ready.TargetCopyID != "copy-target" ||
		ready.TargetThreadID != "thread-1" || ready.TargetNativeKey != "native-1" {
		t.Fatalf("ready = %+v", ready)
	}

	// A repeated report and a repeated confirm both stay ready.
	repeat := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, targetToken, mustJSON(t, map[string]any{
		"action": "target_report", "report": report,
	}), "", nil)
	if repeat.Code != http.StatusOK || decodeHandoff(t, repeat.Body.Bytes()).Status != handoff.StatusReady {
		t.Fatalf("repeat report = %d %s", repeat.Code, repeat.Body.String())
	}
	again := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, "",
		`{"action":"confirm"}`, "http://127.0.0.1:7433", headerCookie(admin))
	if again.Code != http.StatusOK || decodeHandoff(t, again.Body.Bytes()).Status != handoff.StatusReady {
		t.Fatalf("repeat confirm = %d %s", again.Code, again.Body.String())
	}
}

func TestAdministratorRetriesFailedTargetBind(t *testing.T) {
	srv, store := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	created.Status = handoff.StatusFailed
	created.FailureCode = handoff.FailureTargetBindFailed
	created.FailureMessage = "绑定失败"
	created.SourceHead = testHead
	created.CutID = "cut-1"
	created.TargetThreadID = "thread-1"
	created.TargetNativeKey = "native-1"
	if err := store.UpdateHandoff(t.Context(), created); err != nil {
		t.Fatal(err)
	}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, "",
		`{"action":"retry"}`, "http://127.0.0.1:7433", headerCookie(admin))
	if res.Code != http.StatusOK {
		t.Fatalf("retry = %d %s", res.Code, res.Body.String())
	}
	retried := decodeHandoff(t, res.Body.Bytes())
	if retried.Status != handoff.StatusTargetCreating || retried.TargetThreadID != "thread-1" {
		t.Fatalf("retried = %+v", retried)
	}
	events, err := store.HandoffEvents(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].Action != handoff.EventRetried {
		t.Fatalf("events = %+v", events)
	}
}

func TestConfirmAndTargetReportRejectUnauthorizedCallers(t *testing.T) {
	srv, _ := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	_, targetToken, _ := advanceToSummaryReady(t, srv, created.ID)
	cookie := loginAdmin(t, srv)
	bearer := nonAdminBearer(t, srv, cookie)

	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, bearer,
		`{"action":"confirm"}`, "http://127.0.0.1:7433", nil)
	if res.Code != http.StatusForbidden {
		t.Fatalf("non-admin confirm = %d %s", res.Code, res.Body.String())
	}
	if got, _ := srv.Handoffs.Get(t.Context(), created.ID); got.Status != handoff.StatusSummaryReady {
		t.Fatalf("non-admin confirm advanced: %+v", got)
	}

	// A source device may not report a target session.
	res = hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID,
		pairBlobDevice(t, srv, "dev-source", []string{"*"}), mustJSON(t, map[string]any{
			"action": "target_report",
			"report": handoff.TargetReport{Role: handoff.RoleTarget, Passed: false, FailureCode: handoff.FailureTargetCreateFailed},
		}), "", nil)
	if res.Code != http.StatusForbidden {
		t.Fatalf("source target report = %d %s", res.Code, res.Body.String())
	}
	_ = targetToken
}

func TestLockedTargetRetryAnswersConflict(t *testing.T) {
	srv, store := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	created.Status = handoff.StatusFailed
	created.FailureCode = handoff.FailureTargetCreateFailed
	created.FailureMessage = "创建中断"
	created.TargetCreateProof = handoff.TargetCreateProofUnknown
	if err := store.UpdateHandoff(t.Context(), created); err != nil {
		t.Fatal(err)
	}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, "",
		`{"action":"retry"}`, "http://127.0.0.1:7433", headerCookie(admin))
	if res.Code != http.StatusConflict {
		t.Fatalf("locked retry = %d %s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), "保持锁定") {
		t.Fatalf("blocked reason missing: %s", res.Body.String())
	}
}
