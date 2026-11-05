package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func TestRuntimeReplacementHTTPAdminConfirmationAndDeviceIsolation(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Protocol = lineage.New(st, lineage.Options{})
	token := pairBlobDevice(t, srv, "replacement-device", []string{"git:repo"})
	other := pairBlobDevice(t, srv, "replacement-other", []string{"git:repo"})
	old := lineage.Runtime{DeviceID: "replacement-device", ID: "old", MachineID: "fixture"}
	registered, err := srv.Protocol.Apply(context.Background(), lineage.Caller{Principal: "device:replacement-device", DeviceID: old.DeviceID, Repos: []string{"git:repo"}}, lineage.Request{Version: 1, Action: "runtime.register", RequestID: "register", Runtime: old})
	if err != nil {
		t.Fatal(err)
	}
	old = *registered.Runtime
	next := old
	next.ID = "next"
	tuple := lineage.RuntimeReplacement{OldRuntime: old, NewRuntime: next}
	q := lineage.Request{Version: 1, Action: "runtime.replacement.request", RequestID: "request", Replacement: &tuple}
	call := func(token string, q lineage.Request) *httptest.ResponseRecorder {
		return hubCall(t, srv, http.MethodPost, "/api/hub/protocol/actions", token, mustJSON(t, q), "", nil)
	}
	if response := call(other, q); response.Code != 404 {
		t.Fatalf("cross device: %d", response.Code)
	}
	if response := call("", q); response.Code != 401 {
		t.Fatalf("unauthenticated: %d", response.Code)
	}
	response := call(token, q)
	if response.Code != 200 {
		t.Fatalf("request %d %s", response.Code, response.Body.String())
	}
	var result lineage.Result
	if err = json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	tuple.ID = result.Replacement.ID
	q.Action = "runtime.replacement.confirm"
	q.RequestID = "confirm"
	q.Replacement = &tuple
	if response = call(token, q); response.Code != 404 {
		t.Fatalf("device promoted to admin: %d", response.Code)
	}
	cookie := loginAdmin(t, srv)
	response = hubCall(t, srv, http.MethodPost, "/api/hub/protocol/actions", "", mustJSON(t, q), "http://127.0.0.1:7433", headerCookie(cookie))
	if response.Code != 200 {
		t.Fatalf("confirm %d %s", response.Code, response.Body.String())
	}
	q = lineage.Request{Version: 1, Action: "runtime.register", RequestID: "direct", Runtime: next, Replace: true}
	response = hubCall(t, srv, http.MethodPost, "/api/hub/protocol/actions", "", mustJSON(t, q), "http://127.0.0.1:7433", headerCookie(cookie))
	if response.Code != 404 {
		t.Fatalf("direct admin bypass: %d", response.Code)
	}
}
