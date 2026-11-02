package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/transport/hubclient"
)

type simulatedProcess struct{}

func (*simulatedProcess) Pause(context.Context) error { return nil }
func (*simulatedProcess) Stop(context.Context) error  { return nil }
func (*simulatedProcess) Close() error                { return nil }

func TestRunnerRetriesLostStartAcknowledgementWithoutAnotherProcess(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_retry0001", []string{"*"})
	conn := dialRunner(t, srv, token)
	defer conn.CloseNow()
	var reports atomic.Int32
	handler := srv.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			if reports.Add(1) == 2 {
				http.Error(w, "lost running report", 503)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	transport := &hubclient.ControlClient{HubURL: server.URL}
	ctx := context.Background()
	run := sessions.Run{ID: "run-retry", DeviceID: "dev_retry0001", RuntimeID: "rt-dev_retry0001", NativeKey: "native"}
	if _, err := srv.Executions.Apply(ctx, "platform-retry", sessions.ExecutionRequest{Action: "start", Run: run}); err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	x := &runner.Executor{Dir: t.TempDir(), Transport: transport, Start: func(context.Context, sessions.Run) (runner.ManagedProcess, error) {
		starts.Add(1)
		return &simulatedProcess{}, nil
	}}
	x.Bind(run.DeviceID, run.RuntimeID)
	defer x.Close()
	flush := func(context.Context, string) (sessions.HistoryCursor, error) {
		return sessions.HistoryCursor{}, fmt.Errorf("unexpected flush")
	}
	if err := x.Step(ctx, token, flush); err == nil {
		t.Fatal("lost report must be observed")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := x.Step(ctx, token, flush); err != nil {
				t.Errorf("retry: %v", err)
			}
		}()
	}
	wg.Wait()
	if starts.Load() != 1 {
		t.Fatalf("started %d processes", starts.Load())
	}
	e, err := srv.Executions.Get(ctx, "platform-retry")
	if err != nil || e.Runs[run.ID].State != sessions.RunRunning {
		t.Fatalf("run not recovered: %+v %v", e, err)
	}
}
