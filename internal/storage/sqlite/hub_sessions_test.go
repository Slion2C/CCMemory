package sqlite

import (
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHubDiscoverySelectionAndPersistentIdentity(t *testing.T) {
	f := newProtocolFixture(t)
	f.svc.AutoListen = true
	f.clock.Store(time.Now().Unix())
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	actor := lineage.Caller{Principal: "runner", DeviceID: "a", Repos: []string{"*"}}
	v := lineage.Listening{ID: "new-file", NativeKey: sessions.Key("claude", "11111111-1111-4111-8111-111111111111"), Agent: "claude", Title: "local", RepoKey: "local:a", CWD: "C:/work"}
	inv, err := f.svc.Inventory(ctx, actor, "a", []lineage.Listening{v}, true, f.a)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Candidates) != 1 || inv.Candidates[0].Selected || inv.Candidates[0].LineageID != "" {
		t.Fatalf("discovery imported session: %+v", inv)
	}
	before, _ := f.svc.Sessions(ctx, admin)
	selected, err := f.svc.SelectListening(ctx, admin, "a", v.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.svc.SelectListening(ctx, admin, "a", v.ID, true)
	if err != nil || again.LineageID != selected.LineageID {
		t.Fatal("duplicate import", err)
	}
	after, err := f.svc.Sessions(ctx, admin)
	if err != nil || len(after) != len(before)+1 {
		t.Fatalf("wrong session count %d -> %d: %v", len(before), len(after), err)
	}
	var imported *lineage.SessionView
	for i := range after {
		if after[i].ID == selected.LineageID {
			imported = &after[i]
		}
	}
	if imported == nil || imported.Workspace == nil || imported.Workspace.DeviceID != "a" || imported.Workspace.CWD != "C:/work" {
		t.Fatalf("import did not expose the native workspace: %+v", imported)
	}
	inv, err = f.svc.Inventory(ctx, actor, "a", nil, true, f.a)
	if err != nil || len(inv.Candidates) != 1 || !inv.Candidates[0].Selected || inv.Candidates[0].Present {
		t.Fatal("lost selected absent candidate", err)
	}
	if _, err = f.svc.SelectListening(ctx, admin, "a", v.ID, false); err != nil {
		t.Fatal(err)
	}
	retained, _ := f.svc.Sessions(ctx, admin)
	if len(retained) != len(after) {
		t.Fatal("unwatch deleted the logical session")
	}
	if _, err = f.svc.Inventory(ctx, lineage.Caller{Principal: "restricted", DeviceID: "a", Repos: []string{"git:other"}}, "a", nil, false); err != nil {
		t.Fatal(err)
	}
	restricted, err := f.svc.Sessions(ctx, lineage.Caller{Principal: "viewer", Repos: []string{"git:other"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range restricted {
		if session.State.ID == selected.LineageID {
			t.Fatal("leaked session metadata")
		}
	}
}

func TestHubConcurrentStartsAndInitializationBinding(t *testing.T) {
	f := newProtocolFixture(t)
	f.clock.Store(time.Now().Unix())
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	session, err := f.svc.CreateSession(ctx, admin, "new-hub", "test", "claude")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, id := range []string{"run-one", "run-two"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, err := f.svc.StartInWorkspace(ctx, admin, session.State.ID, "a", id, false, f.a.ID, "C:/demo", false)
			errs <- err
		}(id)
	}
	wg.Wait()
	close(errs)
	success := 0
	for err := range errs {
		if err == nil {
			success++
		} else if !errors.Is(err, lineage.ErrConflict) {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatalf("parallel starts accepted %d", success)
	}
	views, _ := f.svc.Sessions(ctx, admin)
	var intent lineage.Run
	for _, view := range views {
		if view.State.ID == session.State.ID {
			intent = view.State.Runs[view.State.CurrentRun]
		}
	}
	if intent.State != "pending" {
		t.Fatalf("start intent is not a pending Run: %+v", intent)
	}
	again, err := f.svc.StartInWorkspace(ctx, admin, session.State.ID, "a", intent.ID, false, f.a.ID, "C:/demo", false)
	if err != nil || again.ID != intent.ID {
		t.Fatal("lost start idempotency", err)
	}
	q := f.q("init.reserve", f.a)
	q.LineageID = session.State.ID
	q.RunID = intent.ID
	res, err := f.svc.Apply(ctx, lineage.Caller{Principal: "runner", DeviceID: "a", Repos: []string{"*"}}, q)
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Lease != nil || res.State.Runs[q.RunID].CopyID != "" || res.State.Runs[q.RunID].State != "initializing" {
		t.Fatal("initialization forged lease or copy")
	}
	ex, err := f.store.ReadExecution(ctx, session.State.ID)
	if err != nil || ex.Runs[ex.CurrentRun].State != "initializing" {
		t.Fatal("initialization view", err)
	}
	cp := lineage.Copy{ID: "fresh-copy", DeviceID: "a", HomeID: "fresh-home", FileInstanceID: "fresh-file", NativeKey: "native-key", LineageID: session.State.ID}
	q = f.q("copy.register", f.a)
	q.LineageID = session.State.ID
	q.Copy = cp
	if _, err = f.svc.Apply(ctx, protocolAdmin(), q); err != nil {
		t.Fatal(err)
	}
	q = f.q("init.bind_copy", f.a)
	q.LineageID = session.State.ID
	q.RunID = intent.ID
	q.Copy = cp
	if _, err = f.svc.Apply(ctx, protocolAdmin(), q); err != nil {
		t.Fatal(err)
	}
	q = f.q("lease.activate", f.a)
	q.LineageID = session.State.ID
	q.RunID = intent.ID
	q.ReservationID = intent.ID
	q.Copy = cp
	q.SessionAcquired = "yes"
	q.ProcessHandle = "supervised"
	res, err = f.svc.Apply(ctx, protocolAdmin(), q)
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Lease.Mode != "managed" || res.State.CurrentRun != intent.ID {
		t.Fatal("missing managed activation")
	}
}

func TestHubPreparationFailureBeforeReserve(t *testing.T) {
	f := newProtocolFixture(t)
	f.clock.Store(time.Now().Unix())
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	session, err := f.svc.CreateSession(ctx, admin, "hub-broken", "broken", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.svc.StartInWorkspace(ctx, admin, session.State.ID, "a", "run-broken", false, f.a.ID, "C:/demo", false); err != nil {
		t.Fatal(err)
	}
	q := f.q("run.fail", f.a)
	q.LineageID = session.State.ID
	q.RunID = "run-broken"
	q.Failure = &lineage.StartFailure{Reason: "preparation_failed", ProcessState: "not_created", SessionAcquired: "never", Message: "checkpoint_lag"}
	if _, err = f.svc.Apply(ctx, protocolAdmin(), q); err != nil {
		t.Fatal(err)
	}
	state, err := f.svc.Get(ctx, admin, session.State.ID)
	if err != nil {
		t.Fatal(err)
	}
	run := state.Runs["run-broken"]
	if run.State != "not_started" || run.Failure == nil || run.Failure.Message != "checkpoint_lag" {
		t.Fatalf("preparation failure not recorded on the Run: %+v", run)
	}
	if err = sessions.NewExecutions(f.store).Recover(ctx, "", ""); err != nil {
		t.Fatalf("recover after preparation failure: %v", err)
	}
	after, err := f.svc.Get(ctx, admin, session.State.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run = after.Runs["run-broken"]; run.State != "not_started" || run.Failure == nil || run.Failure.Message != "checkpoint_lag" {
		t.Fatalf("recovery lost preparation failure: %+v", run)
	}
}

func TestRuntimeReleaseSurvivesUnknownRun(t *testing.T) {
	f := newProtocolFixture(t)
	f.clock.Store(time.Now().Unix())
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	session, err := f.svc.CreateSession(ctx, admin, "hub-unknown", "unknown", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.svc.StartInWorkspace(ctx, admin, session.State.ID, "a", "run-unknown", false, f.a.ID, "C:/demo", false); err != nil {
		t.Fatal(err)
	}
	q := f.q("run.fail", f.a)
	q.LineageID, q.RunID = session.State.ID, "run-unknown"
	q.Failure = &lineage.StartFailure{Reason: "unknown", ProcessState: "created_alive_or_unknown", SessionAcquired: "yes"}
	if _, err = f.svc.Apply(ctx, protocolAdmin(), q); err != nil {
		t.Fatal(err)
	}
	state, err := f.svc.Get(ctx, admin, session.State.ID)
	if err != nil || state.Runs["run-unknown"].State != "stop_unknown" {
		t.Fatalf("setup did not create stop_unknown: %+v %v", state, err)
	}
	if _, err = f.svc.Apply(ctx, protocolAdmin(), lineage.Request{Version: lineage.Version, Action: "runtime.release", RequestID: "release-unknown", Runtime: f.a}); err != nil {
		t.Fatalf("release blocked by unknown run: %v", err)
	}
	next := lineage.Runtime{DeviceID: "a", ID: "a-runtime-new", MachineID: "a", Generation: f.a.Generation}
	res, err := f.svc.Apply(ctx, protocolAdmin(), lineage.Request{Version: lineage.Version, Action: "runtime.register", RequestID: "register-after-unknown", Runtime: next})
	if err != nil {
		t.Fatalf("register after release: %v", err)
	}
	if res.Runtime == nil || res.Runtime.Generation != f.a.Generation+1 {
		t.Fatalf("runtime was not replaced: %+v", res.Runtime)
	}
	if state, err = f.svc.Get(ctx, admin, session.State.ID); err != nil || state.Runs["run-unknown"].State != "stop_unknown" {
		t.Fatalf("release faked a stop: %+v %v", state, err)
	}
}

func TestRuntimeReleaseRefusesInitializingRun(t *testing.T) {
	f := newProtocolFixture(t)
	f.clock.Store(time.Now().Unix())
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	session, err := f.svc.CreateSession(ctx, admin, "hub-initializing", "initializing", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.svc.StartInWorkspace(ctx, admin, session.State.ID, "a", "run-initializing", false, f.a.ID, "C:/demo", false); err != nil {
		t.Fatal(err)
	}
	q := f.q("init.reserve", f.a)
	q.LineageID, q.RunID = session.State.ID, "run-initializing"
	if _, err = f.svc.Apply(ctx, protocolAdmin(), q); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.Apply(ctx, protocolAdmin(), lineage.Request{Version: lineage.Version, Action: "runtime.release", RequestID: "release-initializing", Runtime: f.a})
	if !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("release while initializing: got %v", err)
	}
}

func TestHubDeleteSessionRemovesOwnedDataAndUnlinksDiscovery(t *testing.T) {
	f := newProtocolFixture(t)
	f.clock.Store(time.Now().Unix())
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	actor := lineage.Caller{Principal: "runner", DeviceID: "a", Repos: []string{"*"}}
	v := lineage.Listening{ID: "delete-file", NativeKey: sessions.Key("claude", "22222222-2222-4222-8222-222222222222"), Agent: "claude", Title: "delete me", RepoKey: "git:host/org/repo", CWD: "C:/work"}
	if _, err := f.svc.Inventory(ctx, actor, "a", []lineage.Listening{v}, true, f.a); err != nil {
		t.Fatal(err)
	}
	selected, err := f.svc.SelectListening(ctx, admin, "a", v.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	cp := lineage.Copy{ID: "delete-copy", DeviceID: "a", HomeID: "delete-home", FileInstanceID: "delete-file-instance", NativeKey: v.NativeKey, LineageID: selected.LineageID}
	q := f.q("copy.register", f.a)
	q.LineageID, q.Copy = selected.LineageID, cp
	if _, err = f.svc.Apply(ctx, protocolAdmin(), q); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.write.Exec(`INSERT INTO protocol_history(lineage_id,record_count,history_offset,chain_hash,line) VALUES(?,?,?,?,?)`, selected.LineageID, 1, 1, "hash", `{"n":1}`); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.write.Exec(`INSERT INTO protocol_entity_ids(kind,id,lineage_id) VALUES('run','delete-run',?)`, selected.LineageID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.write.Exec(`INSERT INTO execution_operation_journal(lineage_id,progress_json) VALUES(?,'{}')`, selected.LineageID); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	if _, err = f.store.write.Exec(`INSERT INTO blob_objects(sha256,size,created_at) VALUES(?,?,?)`, digest, 1, "2026-11-03T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.write.Exec(`INSERT INTO protocol_object_pins(lineage_id,checkpoint_id,sha256) VALUES(?,?,?)`, selected.LineageID, "delete-checkpoint", digest); err != nil {
		t.Fatal(err)
	}

	if err = f.svc.DeleteSession(ctx, admin, selected.LineageID); err != nil {
		t.Fatal(err)
	}
	views, err := f.svc.Sessions(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range views {
		if view.State.ID == selected.LineageID {
			t.Fatal("deleted session is still listed")
		}
	}
	for table, query := range map[string]string{
		"history":  `SELECT COUNT(*) FROM protocol_history WHERE lineage_id=?`,
		"pins":     `SELECT COUNT(*) FROM protocol_object_pins WHERE lineage_id=?`,
		"entities": `SELECT COUNT(*) FROM protocol_entity_ids WHERE lineage_id=?`,
		"journal":  `SELECT COUNT(*) FROM execution_operation_journal WHERE lineage_id=?`,
		"copies":   `SELECT COUNT(*) FROM protocol_copies WHERE lineage_id=?`,
		"lineage":  `SELECT COUNT(*) FROM protocol_lineages WHERE lineage_id=?`,
	} {
		var n int
		if err = f.store.read.QueryRow(query, selected.LineageID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%s rows survived deletion: %d", table, n)
		}
	}
	inv, err := f.svc.Inventory(ctx, actor, "a", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Candidates) != 1 {
		t.Fatalf("candidate lost after deletion: %+v", inv.Candidates)
	}
	if c := inv.Candidates[0]; c.LineageID != "" || c.CopyID != "" || c.Selected || !c.Present {
		t.Fatalf("discovery row still bound after deletion: %+v", c)
	}
	if _, err = f.svc.Get(ctx, protocolAdmin(), "x0"); err != nil {
		t.Fatal("unrelated lineage was deleted", err)
	}
}

func TestHubDeleteSessionRefusesActivePendingUnknownAndParent(t *testing.T) {
	f := newProtocolFixture(t)
	f.clock.Store(time.Now().Unix())
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	reject := func(id string, operation string) {
		t.Helper()
		if err := f.svc.DeleteSession(ctx, admin, id); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("%s deletion: %v", operation, err)
		}
	}

	pending, _ := f.svc.CreateSession(ctx, admin, "delete-pending", "pending", "claude")
	if _, err := f.svc.StartInWorkspace(ctx, admin, pending.State.ID, "a", "run-pending", false, f.a.ID, "C:/demo", false); err != nil {
		t.Fatal(err)
	}
	reject(pending.State.ID, "pending")
	if err := f.svc.StopSession(ctx, admin, pending.State.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteSession(ctx, admin, pending.State.ID); err != nil {
		t.Fatalf("cancelled start could not be deleted: %v", err)
	}

	live, _ := f.svc.CreateSession(ctx, admin, "delete-live", "live", "claude")
	if _, err := f.svc.StartInWorkspace(ctx, admin, live.State.ID, "a", "run-live", false, f.a.ID, "C:/demo", false); err != nil {
		t.Fatal(err)
	}
	q := f.q("init.reserve", f.a)
	q.LineageID, q.RunID = live.State.ID, "run-live"
	if _, err := f.svc.Apply(ctx, protocolAdmin(), q); err != nil {
		t.Fatal(err)
	}
	reject(live.State.ID, "live")

	unknown, _ := f.svc.CreateSession(ctx, admin, "delete-unknown", "unknown", "claude")
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State(unknown.State.ID)
		if err != nil {
			return err
		}
		state.CurrentRun = "run-unknown"
		state.Runs[state.CurrentRun] = lineage.Run{ID: state.CurrentRun, Runtime: f.a, State: "stop_unknown", SessionAcquired: "unknown"}
		return tx.PutState(state)
	}); err != nil {
		t.Fatal(err)
	}
	reject(unknown.State.ID, "unknown")

	parent, _ := f.svc.CreateSession(ctx, admin, "delete-parent", "parent", "claude")
	child, _ := f.svc.CreateSession(ctx, admin, "delete-child", "child", "claude")
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State(child.State.ID)
		if err != nil {
			return err
		}
		state.Parent = &lineage.Parent{LineageID: parent.State.ID, CheckpointID: "checkpoint", Head: lineage.EmptyHead()}
		return tx.PutState(state)
	}); err != nil {
		t.Fatal(err)
	}
	reject(parent.State.ID, "parent")
}

func protocolAdmin() lineage.Caller {
	return lineage.Caller{Principal: "runner", DeviceID: "a", Repos: []string{"*"}}
}

func TestHubInitializationExpiryIsUnknownNotStopped(t *testing.T) {
	f := newProtocolFixture(t)
	q := f.q("lineage.create", f.a)
	q.LineageID = "empty"
	q.RepoKey = "git:host/org/repo"
	f.apply(q)
	q = f.q("init.reserve", f.a)
	q.LineageID = "empty"
	q.RunID = "init-run"
	f.apply(q)
	f.clock.Add(61)
	s, err := f.svc.Get(context.Background(), protocolAdmin(), "empty")
	if err != nil {
		t.Fatal(err)
	}
	if s.Runs["init-run"].State != "stop_unknown" || s.Runs["init-run"].Evidence != nil || s.Lease != nil {
		t.Fatal("reservation expiry invented process stop")
	}
}
func TestLateFinalCheckpointAfterOrdinaryStop(t *testing.T) {
	f := newProtocolFixture(t)
	f.svc = lineage.New(f.store, lineage.Options{Now: func() time.Time { return time.Unix(f.clock.Load(), 0) }, VerifyCheckpoint: func(context.Context, lineage.Copy, lineage.Checkpoint) error { return nil }})
	claim := f.managed()
	cp := f.checkpointWithCode(claim, f.state().HistoryHead)
	cp.Checkpoint.Recoverability = "verified"
	q := f.q("stop.evidence", f.a)
	zero := uint32(0)
	q.RunID = "run-a"
	q.Claim = claim
	q.Evidence = &lineage.Evidence{ID: "stop-no-package", RunID: "run-a", EpochAtStop: claim.Epoch, Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &zero, FinalHistory: f.state().HistoryHead}
	f.apply(q)
	if f.state().Lease == nil || f.state().Lease.Mode != "observed" || f.state().Recoverable {
		t.Fatal("ordinary stop required checkpoint or claimed recovery")
	}
	f.apply(cp)
	// The late final checkpoint is accepted, but readiness still needs its own accepted evidence.
	seedGateAcceptance(t, f, *cp.Checkpoint, f.a, f.ca, "late-final-after-stop")
	f.store.SetRecoveryVerificationEnabled(true)
	state := f.state()
	if !state.Recoverable || state.Checkpoints[cp.Checkpoint.ID].Archived {
		t.Fatal("late frozen final checkpoint with accepted evidence did not become recoverable")
	}
}

func TestLateFinalCheckpointAfterStopAndObservedResumption(t *testing.T) {
	f := newProtocolFixture(t)
	f.svc = lineage.New(f.store, lineage.Options{Now: func() time.Time { return time.Unix(f.clock.Load(), 0) }, VerifyCheckpoint: func(context.Context, lineage.Copy, lineage.Checkpoint) error { return nil }})
	claim := f.managed()
	cp := f.checkpointWithCode(claim, f.state().HistoryHead)
	cp.Checkpoint.Recoverability = "verified"
	q := f.q("stop.evidence", f.a)
	zero := uint32(0)
	q.RunID = "run-a"
	q.Claim = claim
	q.Evidence = &lineage.Evidence{ID: "stop-no-package", RunID: "run-a", EpochAtStop: claim.Epoch, Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &zero, FinalHistory: f.state().HistoryHead}
	f.apply(q)
	if f.state().Lease == nil || f.state().Lease.Mode != "observed" || f.state().Recoverable {
		t.Fatal("ordinary stop required checkpoint or claimed recovery")
	}
	// Expire the downgraded lease before resuming observation with a new epoch.
	f.clock.Add(61)
	observer := f.q("observer.register", f.a)
	observer.Base = f.state().HistoryHead
	observer.LocalHead = observer.Base
	observer.WantLease = true
	f.apply(observer)
	if f.state().Lease.Mode != "observed" || f.state().Epoch <= claim.Epoch {
		t.Fatal("listener did not resume responsibility")
	}
	f.apply(cp)
	seedGateAcceptance(t, f, *cp.Checkpoint, f.a, f.ca, "late-final-after-resume")
	f.store.SetRecoveryVerificationEnabled(true)
	state := f.state()
	if !state.Recoverable || state.Checkpoints[cp.Checkpoint.ID].Archived {
		t.Fatal("late frozen final checkpoint with accepted evidence did not become recoverable")
	}
}
