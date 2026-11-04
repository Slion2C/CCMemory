package httpapi

import (
	"agentrepo/internal/sessions"
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestHandoffPreflightFailureLeavesSourceRunning(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	admin := loginAdmin(t, srv)
	source := sessions.RunView{ID: "source", DeviceID: "dev_source25", RuntimeID: "rt-dev_source25", NativeKey: "claude:test"}
	sourceToken := pairBlobDevice(t, srv, source.DeviceID, []string{"*"})
	sourceConn := dialRunner(t, srv, sourceToken)
	defer sourceConn.CloseNow()
	target := sessions.RunView{ID: "target", DeviceID: "dev_target25", RuntimeID: "rt-dev_target25", NativeKey: source.NativeKey}
	token := pairBlobDevice(t, srv, target.DeviceID, []string{"*"})
	conn := dialRunner(t, srv, token)
	defer conn.CloseNow()
	e, err := srv.Executions.Apply(context.Background(), "transfer", sessions.ExecutionRequest{Action: "start", Run: source})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: e.Runs[source.ID].Claim(e.Key)}); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"action": "prepare", "handoffId": "handoff25", "run": target, "targetCwd": "C:/target"}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/executions/transfer", "", mustJSON(t, body), "http://127.0.0.1:7433", headerCookie(admin))
	if res.Code != 200 {
		t.Fatalf("prepare: %d %s", res.Code, res.Body.String())
	}
	var got sessions.ExecutionView
	if err = json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.OwnerVersion != 1 || got.Runs[source.ID].State != sessions.RunRunning {
		t.Fatal("preflight stopped source")
	}
	// A different target cannot replace the first request under the same id.
	body["targetCwd"] = "C:/different"
	res = hubCall(t, srv, http.MethodPost, "/api/hub/executions/transfer", "", mustJSON(t, body), "http://127.0.0.1:7433", headerCookie(admin))
	if res.Code != 409 {
		t.Fatalf("changed replay: %d", res.Code)
	}
	res = hubCall(t, srv, http.MethodPost, "/api/hub/executions/transfer", sourceToken, mustJSON(t, map[string]any{
		"action": "transfer_report", "claim": got.Runs[source.ID].Claim(got.Key),
		"report": map[string]any{"attempt": 1, "phase": "source", "error": "源工作区有未提交修改"},
	}), "", nil)
	if res.Code != 200 {
		t.Fatalf("report: %d %s", res.Code, res.Body.String())
	}
	if err = json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Transfer.Phase != "failed" || got.Transfer.Error != "源工作区有未提交修改" || got.Runs[source.ID].State != sessions.RunRunning || got.OwnerVersion != 1 {
		t.Fatalf("failure changed owner: %+v", got)
	}
}
