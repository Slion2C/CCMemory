package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/content"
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
	stops     int
	paused    bool
	exitError string
}

func (p *protocolProcess) Exited() bool      { return p.exitError != "" }
func (p *protocolProcess) ExitError() string { return p.exitError }

func (p *protocolProcess) Pause(context.Context) error { p.paused = true; return nil }
func (p *protocolProcess) Stop(context.Context) error {
	if !p.paused {
		return errors.New("input still open")
	}
	p.stops++
	return nil
}
func (p *protocolProcess) Close() error { return nil }

func TestProtocolRunnerReportsNativeFailureAfterActivation(t *testing.T) {
	p, transport, id := protocolSetup(t)
	defer p.Close()
	process := &protocolProcess{}
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{Process: process, Handle: "native-process"}, nil
	}
	reserveProtocol(t, transport, id, "resume-fails")
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	process.exitError = "Agent 进程退出：exit status 1"
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	state, err := transport.service.Get(context.Background(), protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	run := state.Runs["resume-fails"]
	if run.State != "stopped" || run.Evidence == nil || run.Failure == nil || run.Failure.Message != process.exitError {
		t.Fatalf("native failure was lost: %+v", run)
	}
}

func protocolSetup(t *testing.T) (*runner.ProtocolRunner, *protocolTransport, string) {
	t.Helper()
	dir := t.TempDir()
	home := t.TempDir()
	workspace := t.TempDir()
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
	p := &runner.ProtocolRunner{Dir: dir, Transport: transport, Source: protocolSource{sessions.Session{Key: "native", Agent: "claude", ID: "id", File: file, Home: home, CWD: workspace, RepoKey: "git:repo"}}, Adapters: map[string]sessions.TranscriptAdapter{"claude": claude.Transcript{}}}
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
func TestProtocolRunnerSkipsReceiptForVanishedLineage(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	transport := &protocolTransport{store: store, service: lineage.New(store, lineage.Options{})}
	zero := uint32(0)
	receipt := runner.ProtocolReceipt{
		LineageID: "hub-vanished",
		Run:       lineage.Run{ID: "run-vanished", Runtime: lineage.Runtime{DeviceID: "a", ID: "old-runtime"}},
		Phase:     "stopped",
		Evidence:  &lineage.Evidence{ID: "stop-run-vanished", RunID: "run-vanished", Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &zero},
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "runner", "protocol-runs", "vanished.json")
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	p := &runner.ProtocolRunner{Dir: dir, Transport: transport, Source: protocolSource{}}
	if err = p.Bind("a", "runtime-orphan"); err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for i := range 2 {
		if err = p.Step(context.Background(), "token"); err != nil {
			t.Fatalf("vanished receipt blocked step %d: %v", i, err)
		}
	}
	saved, ok := p.Receipt("run-vanished")
	if !ok || !saved.Orphaned {
		t.Fatal("vanished receipt was not parked")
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
	if starts != 1 || s.Runs["lost-activation"].Evidence == nil || s.Runs["lost-activation"].State != "stopped" || s.Lease == nil || s.Lease.Mode != "observed" || s.Lease.Runtime != p.Runtime() {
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

type manyProtocolSource []sessions.Session

func (s manyProtocolSource) Snapshot(context.Context, string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	return s, nil, nil
}

type countedTranscript struct {
	sessions.TranscriptAdapter
	count *int
}

func (a countedTranscript) Decode(raw []byte) ([]sessions.Message, []sessions.Warning) {
	*a.count++
	return a.TranscriptAdapter.Decode(raw)
}
func TestSelectedCopiesSkipUnselectedAndDecodeOnlyNewRecords(t *testing.T) {
	p, _, line := protocolSetup(t)
	defer p.Close()
	item := p.Source.(protocolSource).item
	id, err := runner.CandidateID("a", item)
	if err != nil {
		t.Fatal(err)
	}
	p.Selection = map[string]string{id: line}
	items := manyProtocolSource{item}
	for i := 0; i < 78; i++ {
		other := item
		other.Key = fmt.Sprintf("unselected-%d", i)
		other.File = filepath.Join(item.Home, fmt.Sprintf("unselected-%d.jsonl", i))
		if err = os.WriteFile(other.File, []byte("not valid JSON, must never be decoded\n"), 0600); err != nil {
			t.Fatal(err)
		}
		items = append(items, other)
	}
	p.Source = items
	count := 0
	p.Adapters["claude"] = countedTranscript{p.Adapters["claude"], &count}
	if err = p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("unchanged histories decoded %d records", count)
	}
	f, _ := os.OpenFile(item.File, os.O_APPEND|os.O_WRONLY, 0600)
	f.WriteString("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"next\"}}\n")
	f.Close()
	if err = p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("append decoded %d records, expected only new record", count)
	}
	// A truncated prefix must be rebuilt, never treated as a cached append.
	if err = os.WriteFile(item.File, []byte("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"changed\"}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_ = p.Step(context.Background(), "token")
	if count <= 1 {
		t.Fatal("rewritten native file was not revalidated")
	}
}

func TestHubPendingStartClaimsSyncedLocalCopyWithoutCheckpoint(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	before, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	copyID := before.Lease.CopyID
	copy, err := func() (lineage.Copy, error) {
		snap, e := tr.service.Snapshot(ctx, protocolActor())
		for _, c := range snap.Copies {
			if c.ID == copyID {
				return c, e
			}
		}
		return lineage.Copy{}, e
	}()
	if err != nil {
		t.Fatal(err)
	}
	_, err = tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "observer.release", RequestID: "release-for-local-start", LineageID: id, Runtime: p.Runtime(), Copy: copy, Claim: before.Lease.Claim})
	if err != nil {
		t.Fatal(err)
	}
	_, err = tr.service.StartInWorkspace(ctx, lineage.Caller{Principal: "admin", Admin: true}, id, "a", "hub-local-start", false, "", p.Source.(protocolSource).item.CWD, false)
	if err != nil {
		t.Fatal(err)
	}
	state, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Lease != nil || state.Runs[state.CurrentRun].CopyID != "" || len(state.Checkpoints) != 0 {
		t.Fatal("fixture must have no lease, no selected run copy and no checkpoint")
	}
	item := p.Source.(protocolSource).item
	ok, err := p.CanResumeLocal(ctx, item, copy, state)
	if err != nil || !ok {
		t.Fatalf("local copy is not current: %v", err)
	}
	if err = p.ObserveItem(ctx, item, state, map[string]lineage.Copy{copy.ID: copy}); err != nil {
		t.Fatal(err)
	}
	state, err = tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Reserve(ctx, state, copy, "hub-local-start", false); err != nil {
		t.Fatalf("matching local start incorrectly required a recovery checkpoint: %v", err)
	}
	if state.Lease == nil || state.Lease.Mode != "observed" {
		t.Fatal("explicit local start did not acquire an observed lease")
	}
	starts := 0
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		starts++
		return runner.AcquiredProcess{Process: &protocolProcess{}, Handle: "assumed-native-local-start"}, nil
	}
	if err = p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	if starts != 1 {
		t.Fatalf("expected one process, got %d", starts)
	}
}

func TestSyncedObservationWithoutStartDoesNotClaimIdleLease(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	copy := lineage.Copy{ID: s.Lease.CopyID}
	_, err = tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "observer.release", RequestID: "release-no-start", LineageID: id, Runtime: p.Runtime(), Copy: copy, Claim: s.Lease.Claim})
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	s, err = tr.service.Get(ctx, protocolActor(), id)
	if err != nil || s.Lease != nil {
		t.Fatal("idle observation implicitly claimed a lease", err)
	}
}
func TestHubPendingStartDoesNotClaimStaleLocalCopy(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	claim := s.Lease.Claim
	line := "{\"messages\":[{\"role\":\"user\",\"text\":\"Hub-only record\"}]}\n"
	head, _ := lineage.Advance(s.HistoryHead, []string{line})
	_, err = tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "history.batch", RequestID: "hub-extra", BatchID: "hub-extra", LineageID: id, Runtime: p.Runtime(), Copy: lineage.Copy{ID: claim.CopyID}, Claim: claim, ExpectedHead: s.HistoryHead, ResultingHead: head, Lines: []string{line}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "observer.release", RequestID: "release-stale", LineageID: id, Runtime: p.Runtime(), Copy: lineage.Copy{ID: claim.CopyID}, Claim: claim})
	if err != nil {
		t.Fatal(err)
	}
	_, err = tr.service.StartInWorkspace(ctx, lineage.Caller{Principal: "admin", Admin: true}, id, "a", "hub-stale-start", false, "", p.Source.(protocolSource).item.CWD, false)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := tr.service.Snapshot(ctx, protocolActor())
	if err != nil {
		t.Fatal(err)
	}
	var copy lineage.Copy
	for _, c := range snap.Copies {
		if c.ID == claim.CopyID {
			copy = c
		}
	}
	s, err = tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	item := p.Source.(protocolSource).item
	matches, err := p.CanResumeLocal(ctx, item, copy, s)
	if err != nil || matches {
		t.Fatal("stale local copy accepted", err)
	}
	if err = p.ObserveItem(ctx, item, s, map[string]lineage.Copy{copy.ID: copy}); err != nil {
		t.Fatal(err)
	}
	s, err = tr.service.Get(ctx, protocolActor(), id)
	if err != nil || s.Lease != nil || s.HistoryHead != head {
		t.Fatal("stale copy changed upload authority or Hub history", err)
	}
	if err = p.Reserve(ctx, s, copy, "hub-stale-start", false); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatalf("stale copy bypassed checkpoint recovery: %v", err)
	}
}

func TestSelectedListenerClaimsAndRenewsIdleObservedLease(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	claim := s.Lease.Claim
	_, err = tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "observer.release", RequestID: "selected-listener-release", LineageID: id, Runtime: p.Runtime(), Copy: lineage.Copy{ID: claim.CopyID}, Claim: claim})
	if err != nil {
		t.Fatal(err)
	}
	p.Selection = map[string]string{claim.CopyID: id}
	if err = p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	s, err = tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if s.Lease == nil || s.Lease.Mode != "observed" || s.Lease.CopyID != claim.CopyID || len(s.Runs) != 0 {
		t.Fatal("selected idle listener did not take update responsibility")
	}
	epoch := s.Lease.Epoch
	expiry := s.Lease.ExpiresAt
	head := s.HistoryHead
	if err = p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	s, err = tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if s.Lease == nil || s.Lease.Epoch != epoch || s.Lease.ExpiresAt.Before(expiry) || s.HistoryHead != head {
		t.Fatal("idle lease was not renewed without fabricating new history")
	}
	p.Selection = map[string]string{}
	snap, err := tr.service.Snapshot(ctx, protocolActor())
	if err != nil {
		t.Fatal(err)
	}
	if err = p.ReleaseUnselected(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err = p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	s, err = tr.service.Get(ctx, protocolActor(), id)
	if err != nil || s.Lease != nil {
		t.Fatal("unselected session kept its observed lease", err)
	}
}
func TestSelectedObserverYieldsToExplicitStartOnAnotherRunner(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	p.Selection = map[string]string{s.Lease.CopyID: id}
	actorB := lineage.Caller{Principal: "device:b", DeviceID: "b", Repos: []string{"*"}}
	res, err := tr.service.Apply(ctx, actorB, lineage.Request{Version: 1, Action: "runtime.register", RequestID: "register-observer-target", Runtime: lineage.Runtime{DeviceID: "b", ID: "runtime-b", MachineID: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = tr.service.StartInWorkspace(ctx, lineage.Caller{Principal: "admin", Admin: true}, id, "b", "target-b", false, "", p.Source.(protocolSource).item.CWD, false)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := tr.service.Snapshot(ctx, protocolActor())
	if err != nil {
		t.Fatal(err)
	}
	if err = p.ReleaseUnselected(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err = p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	s, err = tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if s.Lease != nil || s.Runs[s.CurrentRun].Runtime != *res.Runtime {
		t.Fatal("old selected listener reclaimed responsibility during target startup")
	}
}

func TestForkObservationKeepsLeaseForSelectedPhysicalCopy(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	s := snapshotState(t, tr, id)
	claim := s.Lease.Claim
	_, err := tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "observer.release", RequestID: "release-before-fork", LineageID: id, Runtime: p.Runtime(), Copy: lineage.Copy{ID: claim.CopyID}, Claim: claim})
	if err != nil {
		t.Fatal(err)
	}
	res, err := tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "fork.create", RequestID: "fork", LineageID: id, Runtime: p.Runtime(), Copy: lineage.Copy{ID: claim.CopyID}, Base: s.HistoryHead, ForkID: "child", ForkCopyID: "child-copy"})
	if err != nil {
		t.Fatal(err)
	}
	epoch := res.State.Epoch
	p.Selection = map[string]string{claim.CopyID: "child"}
	for i := 0; i < 3; i++ {
		snap, err := tr.service.Snapshot(ctx, protocolActor())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.ReleaseUnselected(ctx, snap); err != nil {
			t.Fatal(err)
		}
		if err := p.Step(ctx, "token"); err != nil {
			t.Fatal(err)
		}
	}
	child := snapshotState(t, tr, "child")
	if child.Lease == nil || child.Epoch != epoch {
		t.Fatal("selected fork repeatedly released its lease")
	}
}

func TestRunnerDivergenceWaitsForBranchDecision(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	s := snapshotState(t, tr, id)
	claim := s.Lease.Claim
	cloud := []string{"{\"remote\":true}\n"}
	head, _ := lineage.Advance(s.HistoryHead, cloud)
	_, err := tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "history.batch", RequestID: "remote-tail", BatchID: "remote-tail", LineageID: id, Runtime: p.Runtime(), Copy: lineage.Copy{ID: claim.CopyID}, Claim: claim, ExpectedHead: s.HistoryHead, ResultingHead: head, Lines: cloud})
	if err != nil {
		t.Fatal(err)
	}
	_, err = tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "observer.release", RequestID: "release-for-divergence", LineageID: id, Runtime: p.Runtime(), Copy: lineage.Copy{ID: claim.CopyID}, Claim: claim})
	if err != nil {
		t.Fatal(err)
	}
	file := p.Source.(protocolSource).item.File
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"local divergence\"}}\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := p.Step(ctx, "token"); err != nil {
			t.Fatal(err)
		}
	}
	views, err := tr.service.Sessions(ctx, protocolActor())
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 || len(views[0].Branches) != 1 {
		t.Fatalf("automatic visible fork: %+v", views)
	}
	branch := views[0].Branches[0]
	if branch.Head.Records != 2 || views[0].State.HistoryHead != head {
		t.Fatal("divergent histories were mixed")
	}
	configureProtocolCapture(t, p, tr, p.Source.(protocolSource).item)
	stepCapture := func() {
		t.Helper()
		if err := p.Step(ctx, "token"); err != nil {
			t.Fatal(err)
		}
		p.WaitCaptures()
	}
	stepCapture() // The initial branch automatically requests a checkpoint.
	first := snapshotState(t, tr, branch.ID)
	if first.CheckpointRequest != nil || len(first.Checkpoints) != 1 {
		t.Fatalf("initial branch checkpoint not saved: %+v", first.CheckpointRequest)
	}
	// Native metadata/dependencies can change without changing display history.
	// A new package at the same history cut must not collide with the old ID.
	manifest := strings.Repeat("c", 64)
	registerProtocolManifest(t, tr, manifest)
	capture := p.Capture
	p.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
		cp, err := capture(ctx, r, mode)
		cp.Manifest = manifest
		return cp, err
	}
	for i := 0; i < 2; i++ {
		if err := tr.service.ResolveBranch(ctx, lineage.Caller{Principal: "admin", Admin: true}, id, branch.ID, "checkpoint"); err != nil {
			t.Fatal(err)
		}
		stepCapture()
		got := snapshotState(t, tr, branch.ID)
		if got.CheckpointRequest != nil || len(got.Checkpoints) != i+2 {
			t.Fatalf("branch save must preserve prior snapshots and complete repeated requests: checkpoints=%d request=%+v", len(got.Checkpoints), got.CheckpointRequest)
		}
		if parent := snapshotState(t, tr, id); parent.HistoryHead != head || len(parent.Checkpoints) != 0 {
			t.Fatal("branch checkpoint changed original session")
		}
	}
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.service.ResolveBranch(ctx, lineage.Caller{Principal: "admin", Admin: true}, id, branch.ID, "discard"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := p.Step(ctx, "token"); err != nil {
			t.Fatal(err)
		}
	}
	views, err = tr.service.Sessions(ctx, protocolActor())
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 || len(views[0].Branches) != 0 || string(before) != string(after) {
		t.Fatal("discard recreated branch or changed native file")
	}
}

func TestSupersededCopyCannotReclaimObservation(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	s := snapshotState(t, tr, id)
	old := s.Lease.CopyID
	if err := tr.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		copy, err := tx.Copy(old)
		if err != nil {
			return err
		}
		copy.ID, copy.FileInstanceID = "current-copy", "new-instance"
		if err := tx.PutCopy(copy); err != nil {
			return err
		}
		s.Lease = nil
		s.DeviceCopies = map[string]string{"a": copy.ID}
		return tx.PutState(s)
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	if got := snapshotState(t, tr, id); got.Lease != nil {
		t.Fatal("retained old copy reclaimed lease")
	}
	_, err := tr.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "observer.register", RequestID: "obsolete-observer", LineageID: id, Runtime: p.Runtime(), Copy: lineage.Copy{ID: old}, Base: s.HistoryHead, LocalHead: s.HistoryHead, WantLease: true})
	if !errors.Is(err, lineage.ErrFenced) {
		t.Fatal("Hub accepted superseded copy", err)
	}
}

func configureProtocolCapture(t *testing.T, p *runner.ProtocolRunner, tr *protocolTransport, item sessions.Session) *[]string {
	t.Helper()
	// TEST-ONLY structural verifier: it admits the synthetic capture's verified label so
	// checkpoint.put can be exercised. It is not native resume evidence, and the store
	// still resolves recovery only from signed acceptance (see assertLabelOnlyCheckpoint).
	tr.service = lineage.New(tr.store, lineage.Options{VerifyCheckpoint: func(context.Context, lineage.Copy, lineage.Checkpoint) error { return nil }})
	modes := &[]string{}
	scan := func(ctx context.Context) (lineage.Transcript, error) {
		f, err := os.Open(item.File)
		if err != nil {
			return lineage.Transcript{}, err
		}
		defer f.Close()
		return lineage.ReadTranscript(ctx, f, claude.Transcript{})
	}
	p.StoppedHistory = func(ctx context.Context, _ runner.ProtocolReceipt) (lineage.Transcript, error) {
		return scan(ctx)
	}
	p.CapturedHistory = p.StoppedHistory
	p.Publish = func(context.Context, string, runner.ProtocolReceipt) error { return nil }
	p.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
		*modes = append(*modes, mode)
		got, err := scan(ctx)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		return lineage.Checkpoint{Manifest: strings.Repeat("b", 64), NativeCut: got.Cut, CoversThrough: got.Heads[len(got.Heads)-1], Recoverability: "verified", CaptureMode: mode, Claim: r.Claim}, nil
	}
	registerProtocolManifest(t, tr, strings.Repeat("b", 64))
	return modes
}

// onlyCheckpoint returns the single committed checkpoint, failing when the capture
// produced none or more than one.
func onlyCheckpoint(t *testing.T, s lineage.State, what string) lineage.Checkpoint {
	t.Helper()
	if len(s.Checkpoints) != 1 {
		t.Fatalf("%s checkpoint missing: %+v", what, s.Checkpoints)
	}
	for _, cp := range s.Checkpoints {
		return cp
	}
	return lineage.Checkpoint{}
}

// assertLabelOnlyCheckpoint proves the committed checkpoint is exact while the stored
// "verified" label grants nothing. The store resolves accepted evidence only; a capture
// that merely labelled itself verified leaves the default-closed store non-recoverable.
// The immutable checkpoint keeps its label, cut and covered head, so this is not a
// weaker data check: it pins both the bytes and the absence of authority.
func assertLabelOnlyCheckpoint(t *testing.T, s lineage.State, cp lineage.Checkpoint, mode string) {
	t.Helper()
	if cp.Recoverability != "verified" || cp.CaptureMode != mode {
		t.Fatalf("stored checkpoint identity changed: %+v", cp)
	}
	if cp.Archived {
		t.Fatalf("an exact committed checkpoint must stay live: %+v", cp)
	}
	if s.Recoverable || s.RecoverableCheckpoint != "" {
		t.Fatalf("a label-only checkpoint advertised recovery: recoverable=%v checkpoint=%q",
			s.Recoverable, s.RecoverableCheckpoint)
	}
	hint, ok := s.Recovery[cp.ID]
	if !ok || hint.EffectiveRecoverability != "partial" ||
		len(hint.EvidenceIDs) != 0 || len(hint.Targets) != 0 {
		t.Fatalf("label-only checkpoint must resolve to partial without evidence: %+v", hint)
	}
}

func registerProtocolManifest(t *testing.T, tr *protocolTransport, blob string) {
	t.Helper()
	now := time.Now()
	ctx := context.Background()
	uploadID := "capture-" + blob
	if err := tr.store.CreateBlobUpload(ctx, content.BlobUpload{UploadID: uploadID, SHA256: blob, Size: 0, PartSize: 1, OwnerDeviceID: "a", RepoKey: "git:repo", SessionKey: "device:a:native", Kind: "session-manifest", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.store.FinishBlobUpload(ctx, uploadID, content.BlobObject{SHA256: blob, Size: 0, CreatedAt: now}, content.BlobRef{SHA256: blob, RepoKey: "git:repo", SessionKey: "device:a:native", OwnerDeviceID: "a", Kind: "session-manifest", CreatedAt: now}, now); err != nil {
		t.Fatal(err)
	}
}

func TestProtocolRunnerCapturesManualCheckpoint(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	item := p.Source.(protocolSource).item
	modes := configureProtocolCapture(t, p, tr, item)
	admin := lineage.Caller{Principal: "admin", Admin: true}
	if _, err := tr.service.RequestCheckpoint(ctx, admin, id, "save-manual", ""); err != nil {
		t.Fatal(err)
	}
	if err := p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	// Capture runs on the background worker, so the test waits for that pass.
	p.WaitCaptures()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if s.CheckpointRequest != nil {
		t.Fatal("answered manual request was not cleared")
	}
	cp := onlyCheckpoint(t, s, "manual")
	if cp.CoversThrough != s.HistoryHead || cp.CaptureMode != "live" {
		t.Fatalf("checkpoint does not cover head: %+v", cp)
	}
	native := readNativeTranscript(t, item.File)
	if cp.NativeCut != native.Cut || cp.CoversThrough != native.Heads[len(native.Heads)-1] {
		t.Fatalf("checkpoint does not freeze the exact native tail: cp=%+v native=%+v", cp, native)
	}
	assertLabelOnlyCheckpoint(t, s, cp, "live")
	if len(*modes) != 1 || (*modes)[0] != "live" {
		t.Fatalf("capture modes: %v", *modes)
	}
}

func TestManualRequestReportsPreviouslySeenCaptureFailure(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	configureProtocolCapture(t, p, tr, p.Source.(protocolSource).item)
	p.CheckpointInterval = time.Hour
	p.Capture = func(context.Context, runner.ProtocolReceipt, string) (lineage.Checkpoint, error) {
		return lineage.Checkpoint{}, errors.New("等待 Agent 回合结束及子进程静止")
	}
	step := func() {
		t.Helper()
		if err := p.Step(ctx, "token"); err != nil {
			t.Fatal(err)
		}
		p.WaitCaptures()
	}
	step()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	if _, err := tr.service.RequestCheckpoint(ctx, admin, id, "manual-one", ""); err != nil {
		t.Fatal(err)
	}
	step()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if s.CheckpointRequest == nil || s.CheckpointRequest.Stage != "FAILED" || s.CheckpointRequest.Detail == "" {
		t.Fatalf("manual request did not receive its own failure: %+v", s.CheckpointRequest)
	}
	if _, err := tr.service.RequestCheckpoint(ctx, admin, id, "manual-retry", ""); err != nil {
		t.Fatalf("retry after reported failure: %v", err)
	}
}

func TestProtocolRunnerPeriodicallyCapturesChangedSession(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	item := p.Source.(protocolSource).item
	modes := configureProtocolCapture(t, p, tr, item)
	p.CheckpointInterval = time.Nanosecond
	f, err := os.OpenFile(item.File, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"next\"}}\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err = p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	p.WaitCaptures()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	cp := onlyCheckpoint(t, s, "periodic")
	if cp.CoversThrough != s.HistoryHead || cp.CoversThrough.Records != 2 {
		t.Fatalf("periodic checkpoint did not cover the new record: %+v", cp)
	}
	native := readNativeTranscript(t, item.File)
	if cp.NativeCut != native.Cut || cp.CoversThrough != native.Heads[len(native.Heads)-1] {
		t.Fatalf("periodic checkpoint does not freeze the exact native tail: cp=%+v native=%+v", cp, native)
	}
	assertLabelOnlyCheckpoint(t, s, cp, "live")
	if len(*modes) != 1 || (*modes)[0] != "live" {
		t.Fatalf("capture modes: %v", *modes)
	}
}
