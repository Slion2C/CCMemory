package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// transactionRecorder installs the package test hook that reports writer
// transaction activity. It is restored when the test finishes.
type transactionRecorder struct {
	mu     sync.Mutex
	writes int
	active bool
}

func recordTransactions(t *testing.T) *transactionRecorder {
	t.Helper()
	recorder := &transactionRecorder{}
	protocolTransactionTestHook = func(active bool) {
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		if active {
			recorder.writes++
		}
		recorder.active = active
	}
	t.Cleanup(func() { protocolTransactionTestHook = nil })
	return recorder
}

func (r *transactionRecorder) snapshot() (writes int, active bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writes, r.active
}

func lineageRaw(t *testing.T, s *Store, id string) string {
	t.Helper()
	var raw string
	if err := s.read.QueryRow(`SELECT state_json FROM protocol_lineages WHERE lineage_id=?`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func receiptRow(t *testing.T, s *Store, principal, operation, requestID string) string {
	t.Helper()
	var raw string
	if err := s.read.QueryRow(`SELECT receipt_json FROM protocol_receipts WHERE principal=? AND operation=? AND request_id=?`, principal, operation, requestID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func countRows(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.read.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestCheckpointVerificationRunsOutsideWriteLock is the SQLite-level P1-6 proof:
// the injected verifier observes no active writer transaction, and the whole
// commit opens exactly one short write transaction.
func TestCheckpointVerificationRunsOutsideWriteLock(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	head := f.batch(claim, lineage.EmptyHead(), "{\"n\":1}\n")
	f.apply(head)
	q := f.checkpoint(claim, head.ResultingHead)

	recorder := recordTransactions(t)
	verifier := func(_ context.Context, c lineage.Copy, cp lineage.Checkpoint) error {
		if _, active := recorder.snapshot(); active {
			t.Fatal("checkpoint verifier ran inside the writer transaction")
		}
		if c.ID != q.Copy.ID || cp.ID != q.Checkpoint.ID {
			t.Fatalf("verifier target = %s/%s", c.ID, cp.ID)
		}
		return nil
	}
	f.svc = lineage.New(f.store, lineage.Options{
		Now:              func() time.Time { return time.Unix(f.clock.Load(), 0) },
		VerifyCheckpoint: verifier,
	})
	f.apply(q)
	if writes, _ := recorder.snapshot(); writes != 1 {
		t.Fatalf("checkpoint.put opened %d write transactions, want 1 short commit", writes)
	}
	if _, ok := f.state().Checkpoints[q.Checkpoint.ID]; !ok {
		t.Fatal("checkpoint metadata was not committed")
	}
	if pins := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_object_pins WHERE lineage_id='x0'`); pins == 0 {
		t.Fatal("checkpoint CAS objects were not pinned")
	}
}

// A verification failure stays a typed protocol error and commits nothing.
func TestCheckpointVerificationFailureKeepsErrorAndCommitsNothing(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	head := f.batch(claim, lineage.EmptyHead(), "{\"n\":1}\n")
	f.apply(head)
	q := f.checkpoint(claim, head.ResultingHead)
	f.svc = lineage.New(f.store, lineage.Options{
		Now: func() time.Time { return time.Unix(f.clock.Load(), 0) },
		VerifyCheckpoint: func(context.Context, lineage.Copy, lineage.Checkpoint) error {
			return lineage.ErrConflict
		},
	})
	recorder := recordTransactions(t)
	f.reject(q, lineage.ErrConflict)
	if writes, _ := recorder.snapshot(); writes != 0 {
		t.Fatalf("failed verification opened %d write transactions", writes)
	}
	if pins := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_object_pins`); pins != 0 {
		t.Fatalf("failed verification left %d pins", pins)
	}
	if len(f.state().Checkpoints) != 0 {
		t.Fatal("failed verification persisted checkpoint metadata")
	}
}

// TestHistoryBatchReceiptIsBoundedSummary is the P1-7 receipt proof: a
// history.batch receipt stores a summary (version, head, small result), not the
// complete State JSON, and still replays correctly under a new request ID.
func TestHistoryBatchReceiptIsBoundedSummary(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	q := f.batch(claim, lineage.EmptyHead(), "{\"n\":1}\n")
	first := f.apply(q)
	for _, key := range []struct{ principal, request string }{
		{actor(q.Runtime).Principal, q.RequestID},
		{"x0:" + claim.LeaseID, q.BatchID},
	} {
		raw := receiptRow(t, f.store, key.principal, "history.batch", key.request)
		if strings.Contains(raw, `"runs"`) || strings.Contains(raw, `"checkpoints"`) || strings.Contains(raw, `"issuedClaims"`) {
			t.Fatalf("history.batch receipt embeds the full state JSON: %s", raw)
		}
		if len(raw) > 2048 {
			t.Fatalf("history.batch receipt is %d bytes, want a bounded summary", len(raw))
		}
		var stored struct {
			Hash    string `json:"hash"`
			Summary *struct {
				Version int            `json:"version"`
				StateID string         `json:"stateId"`
				Head    lineage.Head   `json:"head"`
				Result  lineage.Result `json:"result"`
			} `json:"summary"`
		}
		if err := json.Unmarshal([]byte(raw), &stored); err != nil {
			t.Fatalf("receipt JSON: %v", err)
		}
		if stored.Summary == nil {
			t.Fatalf("history.batch receipt is not summarized: %s", raw)
		}
		if stored.Summary.Version != lineage.Version || stored.Summary.StateID != "x0" || stored.Summary.Head != q.ResultingHead {
			t.Fatalf("summary = %+v", stored.Summary)
		}
		if stored.Summary.Result.State != nil {
			t.Fatal("summary embeds a state snapshot")
		}
	}
	// A retry with a new request ID hits the batch-keyed summary and rebuilds the
	// answer from the committed lineage row.
	replay := q
	replay.RequestID = "replay-" + q.RequestID
	second := f.apply(replay)
	if second.State == nil || second.State.HistoryHead != q.ResultingHead {
		t.Fatalf("replayed head = %+v, want %+v", second.State, q.ResultingHead)
	}
	if first.Event == nil || second.Event == nil || second.Event.Seq != first.Event.Seq {
		t.Fatalf("replay lost the accepted event: %+v vs %+v", first.Event, second.Event)
	}
	if countRows(t, f.store, `SELECT COUNT(*) FROM protocol_history WHERE lineage_id='x0'`) != 1 {
		t.Fatal("replay appended the batch twice")
	}
}

// TestDeleteStateCascadesReceiptsAndApprovals is the P1-7 delete proof: deleting
// a lineage removes its protocol receipts (caller- and batch-keyed, summarized or
// legacy) and its approval prompts, without touching another lineage's rows.
func TestDeleteStateCascadesReceiptsAndApprovals(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	q := f.batch(claim, lineage.EmptyHead(), "{\"n\":1}\n")
	f.apply(q)
	ctx := context.Background()
	// One approval prompt and one unrelated receipt that must survive.
	expiry := stamp(time.Now().Add(time.Hour))
	if _, err := f.store.write.ExecContext(ctx, `
		INSERT INTO execution_approvals (approval_id, session_key, run_id, device_id, runtime_id, revision, digest, state, expires_at, state_json)
		VALUES ('approval-1','x0','run-a','a','a-runtime',1,?,'pending',?,'{}')`,
		strings.Repeat("a", 64), expiry); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.write.ExecContext(ctx, `
		INSERT INTO protocol_receipts(principal,operation,request_id,receipt_json,created_at)
		VALUES ('other','observer.register','request-other',?,?)`,
		`{"hash":"other","result":{"state":{"lineageId":"other"}}}`, stamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		return tx.DeleteState("x0")
	}); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_receipts WHERE operation='history.batch' AND substr(principal,1,3)='x0:'`); n != 0 {
		t.Fatalf("%d batch-keyed receipts survived the delete", n)
	}
	if n := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_receipts WHERE principal=? AND operation='history.batch'`, actor(q.Runtime).Principal); n != 0 {
		t.Fatalf("%d caller-keyed receipts survived the delete", n)
	}
	if n := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_receipts WHERE json_extract(receipt_json,'$.summary.stateId')='x0'`); n != 0 {
		t.Fatalf("%d summarized receipts still name the deleted lineage", n)
	}
	if n := countRows(t, f.store, `SELECT COUNT(*) FROM execution_approvals WHERE session_key='x0'`); n != 0 {
		t.Fatalf("%d approval prompts survived the delete", n)
	}
	if n := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_receipts WHERE request_id='request-other'`); n != 1 {
		t.Fatal("delete removed another lineage's receipt")
	}
	if n := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_lineages WHERE lineage_id='x0'`); n != 0 {
		t.Fatal("lineage row survived the delete")
	}
}

// TestCompactPrunesExpiredHistoryReceipts is the P1-7 verify --compact proof:
// only high-frequency content receipts past the retention window are dropped.
func TestCompactPrunesExpiredHistoryReceipts(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-60 * 24 * time.Hour).Format(time.RFC3339Nano)
	fresh := now.Format(time.RFC3339Nano)
	insert := func(principal, operation, request string, createdAt string) {
		if _, err := f.store.write.ExecContext(ctx, `
			INSERT INTO protocol_receipts(principal,operation,request_id,receipt_json,created_at)
			VALUES (?,?,?,?,?)`, principal, operation, request, `{"hash":"h","summary":{"stateId":"x0","result":{}}}`, createdAt); err != nil {
			t.Fatal(err)
		}
	}
	insert("device:a", "history.batch", "old-history", old)
	insert("device:a", "history.batch", "fresh-history", fresh)
	insert("device:a", "live.publish", "old-live", old)
	insert("device:a", "observer.register", "old-register", old)
	insert("x0:lease", "history.batch", "old-batch-key", old)
	if err := f.store.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{"old-history", "old-batch-key", "old-live"} {
		if n := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_receipts WHERE request_id=?`, request); n != 0 {
			t.Fatalf("expired receipt %q survived verify --compact", request)
		}
	}
	for _, request := range []string{"fresh-history", "old-register"} {
		if n := countRows(t, f.store, `SELECT COUNT(*) FROM protocol_receipts WHERE request_id=?`, request); n != 1 {
			t.Fatalf("receipt %q was pruned but must be retained", request)
		}
	}
}

// TestPutStateSyncsOnlyChangedRuns is the P1-7 run-mirror proof: unchanged Runs
// are never re-checked, added Runs are registered and removed Runs are deleted.
func TestPutStateSyncsOnlyChangedRuns(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	putRuns := func(runs map[string]lineage.Run) {
		t.Helper()
		if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
			state, err := tx.State("x0")
			if err != nil {
				return err
			}
			state.Runs = runs
			return tx.PutState(state)
		}); err != nil {
			t.Fatal(err)
		}
	}
	runIDs := func() map[string]bool {
		t.Helper()
		rows, err := f.store.read.Query(`SELECT id FROM protocol_entity_ids WHERE kind='run' AND lineage_id='x0'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out[id] = true
		}
		return out
	}
	putRuns(map[string]lineage.Run{"run-a": {ID: "run-a"}, "run-b": {ID: "run-b"}})
	if got := runIDs(); len(got) != 2 || !got["run-a"] || !got["run-b"] {
		t.Fatalf("run mirror = %v", got)
	}
	// Modify one existing Run: no identity change, so the mirror must stay as-is.
	putRuns(map[string]lineage.Run{"run-a": {ID: "run-a", State: "running"}, "run-b": {ID: "run-b"}})
	if got := runIDs(); len(got) != 2 || !got["run-a"] || !got["run-b"] {
		t.Fatalf("unchanged run identities were rewritten: %v", got)
	}
	// Replace run-b with run-c: only the delta is mirrored.
	putRuns(map[string]lineage.Run{"run-a": {ID: "run-a", State: "running"}, "run-c": {ID: "run-c"}})
	if got := runIDs(); len(got) != 2 || !got["run-a"] || !got["run-c"] || got["run-b"] {
		t.Fatalf("run mirror after replace = %v", got)
	}
	// Global Run identity uniqueness still fences a foreign lineage.
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		foreign := state
		foreign.ID = "x1"
		foreign.Runs = map[string]lineage.Run{"run-a": {ID: "run-a"}}
		return tx.PutState(foreign)
	}); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("cross-lineage run identity = %v, want ErrConflict", err)
	}
}

// TestReadPathsNeverOpenWriter is the P1-8 read-path proof: snapshot, session,
// state, history, live projection and diagnostics reads run on the reader pool
// and open no writer transaction.
func TestReadPathsNeverOpenWriter(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	head := f.batch(claim, lineage.EmptyHead(), "{\"n\":1}\n")
	f.apply(head)
	ctx := context.Background()
	recorder := recordTransactions(t)
	if _, err := f.svc.Snapshot(ctx, actor(f.a)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Sessions(ctx, actor(f.a)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Session(ctx, actor(f.a), "x0"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Get(ctx, actor(f.a), "x0"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.History(ctx, actor(f.a), "x0", 0, 128); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.LiveItems(ctx, actor(f.a), "x0", lineage.KindProjection, 0, 16); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.LiveSearch(ctx, actor(f.a), "x0", "missing", 16); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.LiveStatus(ctx, actor(f.a), "x0"); err != nil {
		t.Fatal(err)
	}
	if writes, _ := recorder.snapshot(); writes != 0 {
		t.Fatalf("read paths opened %d writer transactions", writes)
	}
}

// TestReaderPoolServesConcurrentReadsWhileWriterBusy proves the reader pool is
// real: four reads complete while the single writer connection is held, where the
// historical single-pool design would block on the writer.
func TestReaderPoolServesConcurrentReadsWhileWriterBusy(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	writer, err := f.store.write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.svc.Snapshot(readCtx, actor(f.a)); err != nil {
				errs <- fmt.Errorf("snapshot: %w", err)
			}
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- f.store.ProtocolReadTransaction(readCtx, func(tx lineage.ReadTransaction) error {
			_, err := tx.States()
			return err
		})
	}()
	go func() {
		defer wg.Done()
		_, err := f.store.ListExecutions(readCtx)
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent read while writer busy: %v", err)
		}
	}
}

// TestReadPollsDoNotMigrateWorkspaceCatalog is the P1-8 migration proof: poll
// reads never run the full-table catalogue migration, so a legacy row keeps its
// stored bytes until an explicit initialization.
func TestReadPollsDoNotMigrateWorkspaceCatalog(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	// A legacy row without ProjectID/workspace bindings.
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.ProjectID = ""
		state.WorkspaceBindings = nil
		state.DeviceWorkspaces = nil
		return tx.PutState(state)
	}); err != nil {
		t.Fatal(err)
	}
	before := lineageRaw(t, f.store, "x0")
	recorder := recordTransactions(t)
	for i := 0; i < 3; i++ {
		if _, err := f.svc.Snapshot(ctx, actor(f.a)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Sessions(ctx, actor(f.a)); err != nil {
			t.Fatal(err)
		}
	}
	if writes, _ := recorder.snapshot(); writes != 0 {
		t.Fatalf("poll reads opened %d writer transactions", writes)
	}
	if after := lineageRaw(t, f.store, "x0"); after != before {
		t.Fatal("a poll read migrated and rewrote the legacy lineage state")
	}
	if rows := countRows(t, f.store, `SELECT COUNT(*) FROM project_workspace_catalog`); rows != 0 {
		t.Fatalf("a poll read wrote %d catalogue rows", rows)
	}
}

// TestWorkspaceCatalogMigrationIsOneTime proves the explicit initialization
// migration runs and that a repeat is byte-idempotent.
func TestWorkspaceCatalogMigrationIsOneTime(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	// Seed a legacy device workspace so the migration has a binding to register.
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.ProjectID = ""
		state.WorkspaceBindings = nil
		state.DeviceWorkspaces = map[string]string{"a": "C:/A/repo"}
		return tx.PutState(state)
	}); err != nil {
		t.Fatal(err)
	}
	before := lineageRaw(t, f.store, "x0")
	if err := lineage.MigrateWorkspaceCatalog(ctx, f.store, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	after := lineageRaw(t, f.store, "x0")
	if after == before {
		t.Fatal("initial migration did not register the lineage project")
	}
	var state lineage.State
	if err := json.Unmarshal([]byte(after), &state); err != nil {
		t.Fatal(err)
	}
	if state.ProjectID == "" || len(state.WorkspaceBindings) == 0 {
		t.Fatalf("migrated state lacks project bindings: %+v", state)
	}
	if rows := countRows(t, f.store, `SELECT COUNT(*) FROM project_workspace_catalog`); rows != 1 {
		t.Fatalf("catalogue rows = %d, want 1", rows)
	}
	if err := lineage.MigrateWorkspaceCatalog(ctx, f.store, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if repeat := lineageRaw(t, f.store, "x0"); repeat != after {
		t.Fatal("a repeated initialization migration rewrote the state")
	}
}

// TestIssuedClaimsStayBoundedAcrossLeaseRenewals is the P1-7 in-state bound: many
// lease grants over a long session keep the lineage JSON bounded, retaining the
// active claim and the newest grants.
func TestIssuedClaimsStayBoundedAcrossLeaseRenewals(t *testing.T) {
	f := newProtocolFixture(t)
	f.observe(f.a)
	for i := 0; i < 120; i++ {
		f.clock.Add(61)
		f.observe(f.a)
	}
	state := f.state()
	if len(state.IssuedClaims) > 64 {
		t.Fatalf("issued claims = %d, want the bounded window", len(state.IssuedClaims))
	}
	if state.Lease == nil {
		t.Fatal("fixture lost its active lease")
	}
	if _, ok := state.IssuedClaims[state.Lease.LeaseID]; !ok {
		t.Fatal("the active lease claim was pruned")
	}
}

// TestReadExecutionDoesNotWriteStateBack is the P1-8 execution-view proof: the
// compatibility projection applies the clock/runtime fences in memory only, so
// reading an execution does not unconditionally PutState.
func TestReadExecutionDoesNotWriteStateBack(t *testing.T) {
	f := newProtocolFixture(t)
	f.managed()
	// The fixture lease expires before the real wall clock, so the projection's
	// Expire has a real transition to sample.
	before := lineageRaw(t, f.store, "x0")
	recorder := recordTransactions(t)
	view, err := f.store.ReadExecution(context.Background(), "x0")
	if err != nil {
		t.Fatal(err)
	}
	if writes, _ := recorder.snapshot(); writes != 0 {
		t.Fatalf("ReadExecution opened %d writer transactions", writes)
	}
	if after := lineageRaw(t, f.store, "x0"); after != before {
		t.Fatal("ReadExecution persisted its clock/runtime fences")
	}
	if got := view.Runs["run-a"].State; got != "stop_unknown" {
		t.Fatalf("projected run state = %q, want the in-memory fenced stop_unknown", got)
	}
	// The bulk projection must be read-only too.
	if _, err := f.store.ListExecutions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if after := lineageRaw(t, f.store, "x0"); after != before {
		t.Fatal("ListExecutions persisted its clock/runtime fences")
	}
}
