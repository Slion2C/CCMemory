package httpapi

import (
	"context"
	"errors"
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

type fencedProcess struct{ stopped bool }

func (p *fencedProcess) Pause(context.Context) error { return nil }
func (p *fencedProcess) Stop(context.Context) error  { p.stopped = true; return nil }
func (p *fencedProcess) Close() error                { p.stopped = true; return nil }

func TestHTTPFenceStopsProcessBeforeAnyReconnect(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_fenced01", []string{"*"})
	conn := dialRunner(t, srv, token)
	defer conn.CloseNow()
	handler := srv.Handler()
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts++
			if posts == 2 {
				w.Header().Set("X-AgentRepo-Fenced", "stop")
				http.Error(w, "fenced", 409)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	run := sessions.RunView{ID: "fenced-run", DeviceID: "dev_fenced01", RuntimeID: "rt-dev_fenced01", NativeKey: "native"}
	if _, err := srv.Executions.Apply(context.Background(), "fenced-session", sessions.ExecutionRequest{Action: "start", Run: run}); err != nil {
		t.Fatal(err)
	}
	process := &fencedProcess{}
	x := &runner.Executor{Dir: t.TempDir(), Transport: &hubclient.ControlClient{HubURL: server.URL}, Start: func(context.Context, sessions.RunView) (runner.ManagedProcess, error) { return process, nil }}
	x.Bind(run.DeviceID, run.RuntimeID)
	defer x.Close()
	err := x.Step(context.Background(), token, nil)
	if !errors.Is(err, sessions.ErrExecutionFenced) {
		t.Fatalf("fence error: %v", err)
	}
	if !process.stopped {
		t.Fatal("HTTP-fenced process survived until next connection")
	}
}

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
	run := sessions.RunView{ID: "run-retry", DeviceID: "dev_retry0001", RuntimeID: "rt-dev_retry0001", NativeKey: "native"}
	if _, err := srv.Executions.Apply(ctx, "platform-retry", sessions.ExecutionRequest{Action: "start", Run: run}); err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	x := &runner.Executor{Dir: t.TempDir(), Transport: transport, Start: func(context.Context, sessions.RunView) (runner.ManagedProcess, error) {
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
	// Even an accidentally reused runtime id cannot replay a consumed permit
	// after reconstructing the Runner without its OS supervision handles.
	restarted := &runner.Executor{Dir: x.Dir, Transport: transport, Start: x.Start}
	restarted.Bind(run.DeviceID, run.RuntimeID)
	if err := restarted.Step(ctx, token, flush); !errors.Is(err, sessions.ErrExecutionConflict) {
		t.Fatalf("reconstructed runner replayed consumed permit: %v", err)
	}
	restarted.Close()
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
