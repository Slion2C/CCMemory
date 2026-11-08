package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"agentrepo/internal/handoff"
)

const testHead = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func createHandoffForDeviceTest(t *testing.T, srv *Server, admin string) handoff.Record {
	t.Helper()
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "", mustJSON(t,
		handoffCreateBody("lin-source", "dev-target", "/work/repo", "codex", "req-device-1")),
		"http://127.0.0.1:7433", headerCookie(admin))
	if res.Code != http.StatusOK {
		t.Fatalf("create handoff = %d %s", res.Code, res.Body.String())
	}
	return decodeHandoff(t, res.Body.Bytes())
}

func runPreflightReport(t *testing.T, srv *Server, token, id, role string, passed bool, message string) *handoff.Record {
	t.Helper()
	report := map[string]any{"role": role, "passed": passed, "message": message}
	if passed && role == "source" {
		report["repoKey"] = "git:repo"
		report["commit"] = "abc123"
	}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+id, token, mustJSON(t, map[string]any{
		"action": "preflight_report",
		"report": report,
	}), "", nil)
	if res.Code != http.StatusOK {
		t.Fatalf("preflight %s = %d %s", role, res.Code, res.Body.String())
	}
	record := decodeHandoff(t, res.Body.Bytes())
	return &record
}

func TestDevicePullsAssignedHandoffAndReportsPreflight(t *testing.T) {
	srv, _ := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	sourceToken := pairBlobDevice(t, srv, "dev-source", []string{"*"})

	res := hubCall(t, srv, http.MethodGet, "/api/hub/handoffs/assigned", sourceToken, "", "", nil)
	if res.Code != http.StatusOK {
		t.Fatalf("assigned = %d %s", res.Code, res.Body.String())
	}
	var assigned []handoff.DeviceAssignment
	if err := json.Unmarshal(res.Body.Bytes(), &assigned); err != nil {
		t.Fatalf("decode assigned: %v (%s)", err, res.Body.String())
	}
	if len(assigned) != 1 || assigned[0].Handoff.ID != created.ID ||
		!handoff.HasRole(assigned[0].Roles, handoff.RoleSource) ||
		handoff.HasRole(assigned[0].Roles, handoff.RoleTarget) {
		t.Fatalf("assigned = %+v", assigned)
	}

	got := runPreflightReport(t, srv, sourceToken, created.ID, "source", true, "")
	if got.Status != handoff.StatusPreflighting || got.SourcePreflight != handoff.PreflightPassed ||
		got.SourceRepoKey != "git:repo" || got.SourceCommit != "abc123" {
		t.Fatalf("record = %+v", got)
	}
}

func TestDevicePreflightFailureKeepsSourceRunning(t *testing.T) {
	srv, _ := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	sourceToken := pairBlobDevice(t, srv, "dev-source", []string{"*"})

	got := runPreflightReport(t, srv, sourceToken, created.ID, "source", false, "源工作区有未提交修改")
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailurePreflightFailed ||
		got.FailureMessage != "源工作区有未提交修改" || got.CutID != "" {
		t.Fatalf("record = %+v", got)
	}
	// The failure is durable; a repeated report is idempotent.
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, sourceToken, mustJSON(t, map[string]any{
		"action": "preflight_report",
		"report": map[string]any{"role": "source", "passed": false, "message": "源工作区有未提交修改"},
	}), "", nil)
	if res.Code != http.StatusOK {
		t.Fatalf("repeat = %d %s", res.Code, res.Body.String())
	}
}

func TestDeviceCannotReportForOtherRoleOrDevice(t *testing.T) {
	srv, _ := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	sourceToken := pairBlobDevice(t, srv, "dev-source", []string{"*"})
	otherToken := pairBlobDevice(t, srv, "dev-other", []string{"*"})

	cases := []struct {
		name, token, role string
	}{
		{"source claims target", sourceToken, "target"},
		{"unrelated device", otherToken, "source"},
	}
	for _, tc := range cases {
		res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, tc.token, mustJSON(t, map[string]any{
			"action": "preflight_report",
			"report": map[string]any{"role": tc.role, "passed": true},
		}), "", nil)
		if res.Code != http.StatusForbidden {
			t.Fatalf("%s = %d %s", tc.name, res.Code, res.Body.String())
		}
	}
}

func TestDeviceStopReportMovesToSummarizing(t *testing.T) {
	srv, _ := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	sourceToken := pairBlobDevice(t, srv, "dev-source", []string{"*"})
	targetToken := pairBlobDevice(t, srv, "dev-target", []string{"*"})
	runPreflightReport(t, srv, sourceToken, created.ID, "source", true, "")
	runPreflightReport(t, srv, targetToken, created.ID, "target", true, "")

	body := map[string]any{
		"action": "stop_report",
		"report": map[string]any{
			"role":   "source",
			"passed": true,
			"evidence": map[string]any{
				"supervisor": "windows-job", "inputClosed": true, "activeProcesses": 0, "finalHistoryHead": testHead,
			},
			"cut": map[string]any{
				"cutId": "cut-1", "sourceHead": testHead, "sourceAdapterVersion": "claude-v1", "sourceCopyId": "copy-1",
			},
		},
	}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, sourceToken, mustJSON(t, body), "", nil)
	if res.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", res.Code, res.Body.String())
	}
	got := decodeHandoff(t, res.Body.Bytes())
	if got.Status != handoff.StatusSummarizing || got.CutID != "cut-1" || got.SourceHead != testHead {
		t.Fatalf("record = %+v", got)
	}
	// The report is idempotent.
	res = hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, sourceToken, mustJSON(t, body), "", nil)
	if res.Code != http.StatusOK {
		t.Fatalf("repeat stop = %d %s", res.Code, res.Body.String())
	}
}

func TestDeviceStopReportWithoutEvidenceIsRejected(t *testing.T) {
	srv, _ := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	sourceToken := pairBlobDevice(t, srv, "dev-source", []string{"*"})
	targetToken := pairBlobDevice(t, srv, "dev-target", []string{"*"})
	runPreflightReport(t, srv, sourceToken, created.ID, "source", true, "")
	runPreflightReport(t, srv, targetToken, created.ID, "target", true, "")

	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, sourceToken, mustJSON(t, map[string]any{
		"action": "stop_report",
		"report": map[string]any{"role": "source", "passed": true,
			"cut": map[string]any{"cutId": "cut-1", "sourceHead": testHead, "sourceAdapterVersion": "v1"}},
	}), "", nil)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("missing evidence = %d %s", res.Code, res.Body.String())
	}
}

func TestAdministratorAPIStaysAdministratorOnly(t *testing.T) {
	srv, _ := newHandoffServer(t)
	admin := loginAdmin(t, srv)
	created := createHandoffForDeviceTest(t, srv, admin)
	sourceToken := pairBlobDevice(t, srv, "dev-source", []string{"*"})

	// A device token cannot use the administrator listing or per-record read.
	if res := hubCall(t, srv, http.MethodGet, "/api/hub/handoffs?sourceLineageId=lin-source", sourceToken, "", "", nil); res.Code != http.StatusForbidden && res.Code != http.StatusUnauthorized {
		t.Fatalf("device list = %d", res.Code)
	}
	if res := hubCall(t, srv, http.MethodGet, "/api/hub/handoffs/"+created.ID, sourceToken, "", "", nil); res.Code != http.StatusForbidden && res.Code != http.StatusUnauthorized {
		t.Fatalf("device read = %d", res.Code)
	}
	// An administrator cookie cannot use the device task feed or report path.
	if res := hubCall(t, srv, http.MethodGet, "/api/hub/handoffs/assigned", "", "", "http://127.0.0.1:7433", headerCookie(admin)); res.Code != http.StatusForbidden {
		t.Fatalf("admin assigned = %d", res.Code)
	}
	if res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, "", mustJSON(t, map[string]any{
		"action": "preflight_report",
	}), "http://127.0.0.1:7433", headerCookie(admin)); res.Code != http.StatusNotImplemented {
		t.Fatalf("admin device report = %d", res.Code)
	}
	// Administrator create and cancel still work.
	cancel := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+created.ID, "", `{"action":"cancel"}`, "http://127.0.0.1:7433", headerCookie(admin))
	if cancel.Code != http.StatusOK {
		t.Fatalf("admin cancel = %d %s", cancel.Code, cancel.Body.String())
	}
}
