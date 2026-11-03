package runner_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/sqlite"
)

type protocolSource struct{ item sessions.Session }

func (s protocolSource) Snapshot(context.Context, string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	return []sessions.Session{s.item}, nil, nil
}

type protocolTransport struct {
	service                 *lineage.Service
	store                   *sqlite.Store
	offline, loseActivation bool
}

func (t *protocolTransport) ProtocolAction(ctx context.Context, _ string, q lineage.Request) (lineage.Result, error) {
	if t.offline {
		return lineage.Result{}, errors.New("offline")
	}
	r, err := t.service.Apply(ctx, protocolActor(), q)
	if err == nil && t.loseActivation && (q.Action == "lease.activate" || q.Action == "lease.upgrade") {
		t.loseActivation = false
		return lineage.Result{}, errors.New("lost committed response")
	}
	return r, err
}
func (t *protocolTransport) ProtocolSnapshot(ctx context.Context, _ string) (lineage.Snapshot, error) {
	if t.offline {
		return lineage.Snapshot{}, errors.New("offline")
	}
	return t.service.Snapshot(ctx, protocolActor())
}
func (t *protocolTransport) ProtocolHistory(ctx context.Context, _, id string, after int64) (lineage.HistoryPage, error) {
	return t.service.History(ctx, protocolActor(), id, after, 128)
}
func protocolActor() lineage.Caller {
	return lineage.Caller{Principal: "device:a", DeviceID: "a", Repos: []string{"*"}}
}

type protocolProcess struct {
	stops  int
	paused bool
}

func (p *protocolProcess) Pause(context.Context) error { p.paused = true; return nil }
func (p *protocolProcess) Stop(context.Context) error {
	if !p.paused {
		return errors.New("input still open")
	}
	p.stops++
	return nil
}
func (p *protocolProcess) Close() error { return nil }

func protocolSetup(t *testing.T) (*runner.ProtocolRunner, *protocolTransport, string) {
	t.Helper()
	dir := t.TempDir()
	home := t.TempDir()
	file := filepath.Join(home, "session.jsonl")
	if err := os.WriteFile(file, []byte("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"hello\"}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	transport := &protocolTransport{store: store, service: lineage.New(store, lineage.Options{})}
	p := &runner.ProtocolRunner{Dir: dir, Transport: transport, Source: protocolSource{sessions.Session{Key: "native", Agent: "claude", ID: "id", File: file, Home: home, RepoKey: "git:repo"}}, Adapters: map[string]sessions.TranscriptAdapter{"claude": claude.Transcript{}}}
	if err = p.Bind("a", "runtime-one"); err != nil {
		t.Fatal(err)
	}
	if err = p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	return p, transport, "platform-claude-id"
}
func reserveProtocol(t *testing.T, transport *protocolTransport, id, run string) {
	t.Helper()
	s, err := transport.service.Get(context.Background(), protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	q := lineage.Request{Version: 1, Action: "start.reserve", RequestID: run, LineageID: id, Runtime: s.Lease.Runtime, Claim: s.Lease.Claim, Copy: lineage.Copy{ID: s.Lease.CopyID}, ExpectedHead: s.HistoryHead, RunID: run, ReservationID: "reserve-" + run}
	if _, err = transport.ProtocolAction(context.Background(), "token", q); err != nil {
		t.Fatal(err)
	}
}
func TestProtocolRunnerRequiresNativeAcquisitionAndPreservesObservation(t *testing.T) {
	p, transport, id := protocolSetup(t)
	defer p.Close()
	reserveProtocol(t, transport, id, "not-acquired")
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	s, err := transport.service.Get(context.Background(), protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if s.Runs["not-acquired"].State != "not_started" || s.Lease == nil || s.Lease.Mode != "observed" || s.Epoch != 1 {
		t.Fatalf("unsafe acquisition: %+v", s)
	}
}

func TestProtocolRunnerCanRetryRejectedStartAfterRestart(t *testing.T) {
	p, transport, id := protocolSetup(t)
	reserveProtocol(t, transport, id, "rejected-before-restart")
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	next := &runner.ProtocolRunner{Dir: p.Dir, Transport: transport, Source: p.Source, Adapters: p.Adapters}
	if err := next.Bind("a", "retry-runtime"); err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	process := &protocolProcess{}
	next.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{Process: process, Handle: "assumed-native-retry"}, nil
	}
	if err := next.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	reserveProtocol(t, transport, id, "retried-start")
	if err := next.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	s, _ := transport.service.Get(context.Background(), protocolActor(), id)
	if s.Runs["retried-start"].State != "running" || s.Lease == nil || s.Lease.Mode != "managed" {
		t.Fatalf("retry failed: %+v", s)
	}
}
func TestProtocolRunnerStopsAfterLostActivationResponse(t *testing.T) {
	p, transport, id := protocolSetup(t)
	defer p.Close()
	process := &protocolProcess{}
	starts := 0
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		starts++
		return runner.AcquiredProcess{Process: process, Handle: "native-confirmed"}, nil
	}
	reserveProtocol(t, transport, id, "lost-activation")
	transport.loseActivation = true
	if err := p.Step(context.Background(), "token"); err == nil {
		t.Fatal("lost response not injected")
	}
	if process.stops != 1 {
		t.Fatal("unconfirmed process left running")
	}
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	s, _ := transport.service.Get(context.Background(), protocolActor(), id)
	if starts != 1 || s.Runs["lost-activation"].Evidence == nil || s.Runs["lost-activation"].State != "stopped" || s.Lease != nil {
		t.Fatalf("receipt reconciliation: starts=%d %+v", starts, s)
	}
}
func TestProtocolRunnerOfflineShutdownReplaysBeforeNewRuntime(t *testing.T) {
	p, transport, id := protocolSetup(t)
	process := &protocolProcess{}
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{Process: process, Handle: "native-confirmed"}, nil
	}
	reserveProtocol(t, transport, id, "offline-stop")
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	transport.offline = true
	if err := p.Close(); err == nil {
		t.Fatal("offline report unexpectedly succeeded")
	}
	if process.stops != 1 {
		t.Fatal("offline shutdown did not stop tree")
	}
	transport.offline = false
	next := &runner.ProtocolRunner{Dir: p.Dir, Transport: transport, Source: p.Source, Adapters: p.Adapters}
	if err := next.Bind("a", "runtime-two"); err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := next.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	snap, err := transport.ProtocolSnapshot(context.Background(), "token")
	if err != nil {
		t.Fatal(err)
	}
	s, _ := transport.service.Get(context.Background(), protocolActor(), id)
	if snap.Runtime.ID != "runtime-two" || snap.Runtime.Generation != 2 || s.Runs["offline-stop"].Evidence == nil || s.Runs["offline-stop"].State != "stopped" {
		t.Fatalf("replay/new generation: %+v %+v", snap.Runtime, s)
	}
}

func TestProtocolRunnerStartsSyncedCopyAfterObserverRestart(t *testing.T) {
	for _, tail := range []bool{false, true} {
		t.Run(fmt.Sprintf("append=%v", tail), func(t *testing.T) {
			p, transport, id := protocolSetup(t)
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			next := &runner.ProtocolRunner{Dir: p.Dir, Transport: transport, Source: p.Source, Adapters: p.Adapters}
			if err := next.Bind("a", "restarted-observer"); err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			starts := 0
			next.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
				starts++
				return runner.AcquiredProcess{Process: &protocolProcess{}, Handle: "assumed-native-existing"}, nil
			}
			ctx := context.Background()
			if err := next.Step(ctx, "token"); err != nil {
				t.Fatal(err)
			}
			snap, err := transport.ProtocolSnapshot(ctx, "token")
			if err != nil {
				t.Fatal(err)
			}
			view, err := sessions.NewExecutions(transport.store).Apply(ctx, id, sessions.ExecutionRequest{Action: "start", Run: sessions.RunView{ID: "existing-local", DeviceID: "a", RuntimeID: snap.Runtime.ID, NativeKey: "native"}})
			if err != nil {
				t.Fatalf("same-copy start rejected: %v", err)
			}
			if view.Runs[view.CurrentRun].State != "pending" {
				t.Fatalf("expected local validation before start: %+v", view)
			}
			if tail {
				file, err := os.OpenFile(p.Source.(protocolSource).item.File, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, err = file.WriteString("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"new tail\"}}\n")
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if starts != 0 {
				t.Fatal("process launched before Runner validation")
			}
			if err = next.Step(ctx, "token"); err != nil {
				t.Fatal(err)
			}
			state, err := transport.service.Get(ctx, protocolActor(), id)
			if err != nil {
				t.Fatal(err)
			}
			if starts != 1 || state.Lease == nil || state.Lease.Mode != "managed" || state.Runs["existing-local"].State != "running" || len(state.Checkpoints) != 0 {
				t.Fatalf("same-copy start: starts=%d state=%+v", starts, state)
			}
		})
	}
}

func TestProtocolRunnerPendingStartRejectsChangedLocalCopy(t *testing.T) {
	p, transport, id := protocolSetup(t)
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	next := &runner.ProtocolRunner{Dir: p.Dir, Transport: transport, Source: p.Source, Adapters: p.Adapters}
	if err := next.Bind("a", "verify-copy-runtime"); err != nil {
		t.Fatal(err)
	}
	starts := 0
	next.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		starts++
		return runner.AcquiredProcess{Process: &protocolProcess{}, Handle: "unexpected"}, nil
	}
	ctx := context.Background()
	if err := next.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	snap, _ := transport.ProtocolSnapshot(ctx, "token")
	original := snap.States[0].HistoryHead
	_, err := sessions.NewExecutions(transport.store).Apply(ctx, id, sessions.ExecutionRequest{Action: "start", Run: sessions.RunView{ID: "changed-copy", DeviceID: "a", RuntimeID: snap.Runtime.ID, NativeKey: "native"}})
	if err != nil {
		t.Fatal(err)
	}
	item := p.Source.(protocolSource).item
	if err = os.WriteFile(item.File, []byte("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"changed\"}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = next.Step(ctx, "token"); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatalf("expected changed-copy rejection, got %v", err)
	}
	state, _ := transport.service.Get(ctx, protocolActor(), id)
	if starts != 0 || state.HistoryHead != original || state.Lease != nil {
		t.Fatalf("unchecked copy started or uploaded: starts=%d state=%+v", starts, state)
	}
	if err = next.Close(); err != nil {
		t.Fatal(err)
	}
	state, _ = transport.service.Get(ctx, protocolActor(), id)
	if state.Runs["changed-copy"].State != "not_started" {
		t.Fatal("pending launch stranded after runtime exit")
	}
}
