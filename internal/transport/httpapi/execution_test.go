package httpapi

import (
	"agentrepo/internal/devices"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	"github.com/coder/websocket"
)

func TestExecutionOwnershipIsIndependentFromInputAndBlocksUnprovenHandoff(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	cookie := loginAdmin(t, srv)
	call := func(q sessions.ExecutionRequest, status int) sessions.ExecutionView {
		t.Helper()
		res := hubCall(t, srv, http.MethodPost, "/api/hub/executions/platform-one", "", mustJSON(t, q), "http://127.0.0.1:7433", headerCookie(cookie))
		if res.Code != status {
			t.Fatalf("%s: %d %s", q.Action, res.Code, res.Body.String())
		}
		var out sessions.ExecutionView
		if status == 200 {
			if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	source := sessions.RunView{ID: "run-a", DeviceID: "device-a", RuntimeID: "runtime-a", NativeKey: "codex:test"}
	first := call(sessions.ExecutionRequest{Action: "start", Run: source}, 200)
	if first.OwnerVersion != 1 || first.CurrentRun != "run-a" {
		t.Fatalf("initial: %+v", first)
	}
	call(sessions.ExecutionRequest{Action: "start", Run: source}, 200)
	// A second operation may not replace an unproven executor.
	call(sessions.ExecutionRequest{Action: "start", Run: sessions.RunView{ID: "run-b", DeviceID: "device-b", RuntimeID: "runtime-b", NativeKey: "codex:test"}}, 409)
	claim := first.Runs["run-a"].Claim(first.Key)
	// Running reports are normally sent by the authenticated source Runner.
	if _, err := srv.Executions.Apply(context.Background(), first.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	locked := call(sessions.ExecutionRequest{Action: "input", InputHolder: "browser-a"}, 200)
	switched := call(sessions.ExecutionRequest{Action: "input", InputHolder: "browser-b", InputVersion: locked.InputVersion}, 200)
	if switched.InputVersion != locked.InputVersion+1 || switched.OwnerVersion != 1 || switched.CurrentRun != "run-a" {
		t.Fatalf("input changed execution: %+v", switched)
	}
	target := sessions.RunView{ID: "run-b", DeviceID: "device-b", RuntimeID: "runtime-b", NativeKey: "codex:test"}
	call(sessions.ExecutionRequest{Action: "handoff", HandoffID: "handoff-1", Run: target}, 200)
	call(sessions.ExecutionRequest{Action: "activate", HandoffID: "handoff-1"}, 409)
	// Reusing an id with different parameters is a conflict, not a second command.
	call(sessions.ExecutionRequest{Action: "handoff", HandoffID: "handoff-1", Run: source}, 409)
}

func TestObsoleteSocketDisconnectCannotInvalidateCurrentRun(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	ended := make(chan struct{}, 4)
	srv.afterRunner = func() { ended <- struct{}{} }
	token := pairBlobDevice(t, srv, "dev_sockets01", []string{"*"})
	old := dialRunner(t, srv, token)
	current := dialRunner(t, srv, token)
	defer current.CloseNow()
	for _, conn := range []*websocket.Conn{old, current} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","runtimeId":"rt-dev_sockets01"}`)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
	}
	ctx := context.Background()
	run := sessions.RunView{ID: "socket-run", DeviceID: "dev_sockets01", RuntimeID: "rt-dev_sockets01", NativeKey: "native"}
	e, err := srv.Executions.Apply(ctx, "socket-session", sessions.ExecutionRequest{Action: "start", Run: run})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = srv.Executions.Apply(ctx, e.Key, sessions.ExecutionRequest{Action: "running", Claim: e.Runs[run.ID].Claim(e.Key)}); err != nil {
		t.Fatal(err)
	}
	old.CloseNow()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Fatal("old handler did not finish")
	}
	e, err = srv.Executions.Get(ctx, e.Key)
	if err != nil || e.Runs[run.ID].State != sessions.RunRunning {
		t.Fatalf("old socket invalidated replacement: %+v %v", e, err)
	}
	observer := dialRunner(t, srv, token)
	observer.CloseNow()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Fatal("observer handler did not finish")
	}
	e, err = srv.Executions.Get(ctx, e.Key)
	if err != nil || e.Runs[run.ID].State != sessions.RunRunning {
		t.Fatalf("non-hello socket invalidated execution: %+v %v", e, err)
	}
}

func TestRepairingDeviceWithNarrowerScopeCannotReadOrUpdateOldExecution(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	_ = pairBlobDevice(t, srv, "dev_scope001", []string{"*"})
	run := sessions.RunView{ID: "scope-run", DeviceID: "dev_scope001", RuntimeID: "rt-dev_scope001", NativeKey: "private-native"}
	e, err := srv.Executions.Apply(context.Background(), "private-platform", sessions.ExecutionRequest{Action: "start", Run: run})
	if err != nil {
		t.Fatal(err)
	}
	token := pairBlobDevice(t, srv, "dev_scope001", []string{"git:example/other"})
	conn := dialRunner(t, srv, token)
	defer conn.CloseNow()
	listed := hubCall(t, srv, "GET", "/api/hub/executions", token, "", "", nil)
	if listed.Code != 200 || strings.Contains(listed.Body.String(), "private-platform") {
		t.Fatalf("repaired device leaked old scope: %d %s", listed.Code, listed.Body.String())
	}
	got := hubCall(t, srv, "POST", "/api/hub/executions/private-platform", token, mustJSON(t, sessions.ExecutionRequest{Action: "running", Claim: e.Runs[run.ID].Claim(e.Key)}), "", nil)
	if got.Code != 403 {
		t.Fatalf("old execution writable: %d %s", got.Code, got.Body.String())
	}
}

func TestHubReopenRetainsOwnerAndBlocksNewRuntime(t *testing.T) {
	dir := t.TempDir()
	srv, st, cleanup := newHistoryServer(t, dir)
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	ctx := context.Background()
	run := sessions.RunView{ID: "persisted-run", DeviceID: "dev_persist01", RuntimeID: "old-runtime", NativeKey: "native"}
	e, err := srv.Executions.Apply(ctx, "persisted-platform", sessions.ExecutionRequest{Action: "start", Run: run})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[run.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(ctx, e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	cleanup()
	reopened, store, closeReopened := newHistoryServer(t, dir)
	defer closeReopened()
	reopened.Executions = sessions.NewExecutions(store)
	if err = reopened.Executions.Recover(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	e, err = reopened.Executions.Get(ctx, e.Key)
	if err != nil || e.OwnerVersion != 1 || e.Runs[run.ID].State != sessions.RunUnknown {
		t.Fatalf("reopened ownership: %+v %v", e, err)
	}
	newRun := run
	newRun.ID = "replacement-run"
	newRun.RuntimeID = "new-runtime"
	result := hubCall(t, reopened, "POST", "/api/hub/executions/"+e.Key, "", mustJSON(t, sessions.ExecutionRequest{Action: "start", Run: newRun}), "http://127.0.0.1:7433", headerCookie(loginAdmin(t, reopened)))
	if result.Code != 409 {
		t.Fatalf("restart granted replacement: %d %s", result.Code, result.Body.String())
	}
}

func TestCancelledExecutionPollAlsoReleasesAuthenticationQuery(t *testing.T) {
	dir := t.TempDir()
	srv, st, cleanup := newHistoryServer(t, dir)
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_cancel01", []string{"*"})
	handler := srv.Handler()
	for i := 0; i < 1000; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); time.Sleep(time.Microsecond); cancel() }()
		req := httptest.NewRequest("GET", "http://127.0.0.1:7433/api/hub/executions", nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(httptest.NewRecorder(), req)
		<-done
	}
	cleanup()
	if err := os.Remove(filepath.Join(dir, "hub", "agentrepo.db")); err != nil {
		t.Fatalf("cancelled execution route retained auth query: %v", err)
	}
}

func TestManagedHistoryRequiresCurrentOwnerAndRestartDoesNotReleaseIt(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	ctx := context.Background()
	token := pairBlobDevice(t, srv, "dev_execution01", []string{"*"})
	conn := dialRunner(t, srv, token)
	defer conn.CloseNow()
	// Register the native session through the same device snapshot path.
	if err := srv.Devices.(*devices.Devices).ApplyWorkspaces(ctx, "dev_execution01", devices.Presence{Sessions: []sessions.Session{{Key: "codex:test", Agent: "codex", ID: "test", CWD: "/repo", Project: "/repo"}}, Workspaces: []sessions.RepoWorkspace{{CWD: "/repo", WorktreeRoot: "/repo"}}}); err != nil {
		t.Fatal(err)
	}
	run := sessions.RunView{ID: "run-a", DeviceID: "dev_execution01", RuntimeID: "rt-dev_execution01", NativeKey: "codex:test"}
	e, err := srv.Executions.Apply(ctx, "platform", sessions.ExecutionRequest{Action: "start", Run: run})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[run.ID].Claim(e.Key)
	// The public history append interface must fence even if no Hub handler is involved.
	batch := devices.Presence{SessionKey: run.NativeKey, FileHeadHash: "head", EndOffset: 42}
	if _, _, err = st.AppendHistoryBatch(ctx, run.DeviceID, batch); !errors.Is(err, sessions.ErrExecutionFenced) {
		t.Fatalf("unversioned history: %v", err)
	}
	batch.RunClaim = &claim
	if _, _, err = st.AppendHistoryBatch(ctx, run.DeviceID, batch); err != nil {
		t.Fatal(err)
	}
	stale := claim
	stale.OwnerVersion = 0
	batch.RunClaim = &stale
	if _, _, err = st.AppendHistoryBatch(ctx, run.DeviceID, batch); !errors.Is(err, sessions.ErrExecutionFenced) {
		t.Fatalf("stale history: %v", err)
	}
	if err = srv.Executions.Recover(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	// Reconstructing the service over the same DB cannot authorize another run.
	// Use a local instance: the live runner socket still reads srv.Executions.
	restarted := sessions.NewExecutions(st)
	e, err = restarted.Get(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if e.OwnerVersion != 1 || e.Runs["run-a"].State != sessions.RunUnknown {
		t.Fatalf("restart: %+v", e)
	}
	if _, err = restarted.Apply(ctx, "platform", sessions.ExecutionRequest{Action: "running", Claim: claim}); !errors.Is(err, sessions.ErrExecutionFenced) {
		t.Fatalf("unknown became running: %v", err)
	}
}
