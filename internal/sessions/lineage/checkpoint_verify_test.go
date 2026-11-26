package lineage

import (
	"context"
	"errors"
	"testing"
	"time"

	"agentrepo/internal/sessions"
)

// checkpointVerifyStore is a real Store double for the checkpoint evidence path.
// It records whether a write transaction is executing, so a verifier can prove it
// runs outside the writer. It implements ReadStore to mirror production; a
// separate store type exercises the legacy fallback.
type checkpointVerifyStore struct {
	states      map[string]State
	copies      map[string]Copy
	runtimes    map[string]Runtime
	receipts    map[string]Receipt
	history     map[string][]string
	pins        int
	writeActive bool
	writeTxns   int
	readTxns    int
}

func newCheckpointVerifyStore(state State, runtime Runtime) *checkpointVerifyStore {
	store := &checkpointVerifyStore{
		states:   map[string]State{state.ID: state},
		copies:   map[string]Copy{},
		runtimes: map[string]Runtime{runtime.DeviceID: runtime},
		receipts: map[string]Receipt{},
		history:  map[string][]string{},
	}
	return store
}

func (s *checkpointVerifyStore) ProtocolTransaction(_ context.Context, fn func(Transaction) error) error {
	s.writeTxns++
	s.writeActive = true
	defer func() { s.writeActive = false }()
	return fn(&checkpointVerifyTx{store: s})
}

func (s *checkpointVerifyStore) ProtocolReadTransaction(_ context.Context, fn func(ReadTransaction) error) error {
	s.readTxns++
	return fn(&checkpointVerifyTx{store: s})
}

type checkpointVerifyTx struct {
	Transaction
	store *checkpointVerifyStore
}

func (t *checkpointVerifyTx) Runtime(deviceID string) (Runtime, error) {
	runtime, ok := t.store.runtimes[deviceID]
	if !ok {
		return Runtime{}, ErrMissing
	}
	return runtime, nil
}

func (t *checkpointVerifyTx) State(id string) (State, error) {
	state, ok := t.store.states[id]
	if !ok {
		return State{}, ErrMissing
	}
	return state, nil
}

func (t *checkpointVerifyTx) PutState(state State) error {
	t.store.states[state.ID] = state
	return nil
}

func (t *checkpointVerifyTx) Copy(id string) (Copy, error) {
	copy, ok := t.store.copies[id]
	if !ok {
		return Copy{}, ErrMissing
	}
	return copy, nil
}

func (t *checkpointVerifyTx) Receipt(principal, action, requestID string) (Receipt, error) {
	receipt, ok := t.store.receipts[principal+"|"+action+"|"+requestID]
	if !ok {
		return Receipt{}, ErrMissing
	}
	return receipt, nil
}

func (t *checkpointVerifyTx) PutReceipt(principal, action, requestID string, receipt Receipt) error {
	t.store.receipts[principal+"|"+action+"|"+requestID] = receipt
	return nil
}

func (t *checkpointVerifyTx) HeadAt(id string, records int64) (Head, error) {
	if records == 0 {
		return EmptyHead(), nil
	}
	lines := t.store.history[id]
	if records < 0 || records > int64(len(lines)) {
		return Head{}, ErrMissing
	}
	return Advance(EmptyHead(), lines[:records])
}

func (t *checkpointVerifyTx) Pin(State, Copy, Checkpoint) error {
	t.store.pins++
	return nil
}

// writeOnlyStore hides ProtocolReadTransaction to exercise the legacy fallback.
type writeOnlyStore struct{ core *checkpointVerifyStore }

func (s writeOnlyStore) ProtocolTransaction(ctx context.Context, fn func(Transaction) error) error {
	return s.core.ProtocolTransaction(ctx, fn)
}

func checkpointPutFixture(t *testing.T) (*checkpointVerifyStore, *Service, Request, Runtime, Copy, Claim) {
	t.Helper()
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	runtime := Runtime{DeviceID: "dev-a", ID: "runtime-a", MachineID: "machine-a", Generation: 1}
	claim := Claim{LeaseID: "lease-a", Epoch: 1, Runtime: runtime, CopyID: "copy-a"}
	copy := Copy{ID: "copy-a", DeviceID: "dev-a", HomeID: "home-a", FileInstanceID: "file-a", NativeKey: "codex:session", LineageID: "lin-a"}
	state := State{
		ID: "lin-a", RepoKey: "git:host/org/repo", HistoryHead: EmptyHead(), Epoch: 1,
		Lease:        &Lease{Claim: claim, Mode: "managed", Base: EmptyHead(), ExpiresAt: now.Add(time.Minute)},
		IssuedClaims: map[string]Claim{claim.LeaseID: claim},
		Runs:         map[string]Run{},
		Checkpoints:  map[string]Checkpoint{},
	}
	store := newCheckpointVerifyStore(state, runtime)
	store.copies[copy.ID] = copy
	hash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	q := Request{
		Version: Version, Action: "checkpoint.put", RequestID: "req-put", LineageID: state.ID,
		Runtime: runtime, Claim: claim, Copy: copy,
		Checkpoint: &Checkpoint{
			ID: "cp-a", Manifest: hash, Claim: claim, CoversThrough: EmptyHead(),
			Recoverability: "partial", CaptureMode: "live",
			NativeCut: NativeCut{Hash: hash, AdapterVersion: "test-v1"},
		},
	}
	return store, nil, q, runtime, copy, claim
}

func newCheckpointService(store Store, verifier CheckpointVerifier) *Service {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	return New(store, Options{Now: func() time.Time { return now }, VerifyCheckpoint: verifier})
}

func checkpointCaller() Caller {
	return Caller{Principal: "device:dev-a", DeviceID: "dev-a", Repos: []string{"git:host/org/repo"}}
}

// TestCheckpointPutVerifiesOutsideWriteTransaction is the P1-6 proof: the CAS/Git
// verifier runs between a read-only pre-check and one short write transaction,
// never while the writer lock is held.
func TestCheckpointPutVerifiesOutsideWriteTransaction(t *testing.T) {
	store, _, q, _, _, _ := checkpointPutFixture(t)
	calls := 0
	svc := newCheckpointService(store, func(_ context.Context, c Copy, cp Checkpoint) error {
		calls++
		if store.writeActive {
			t.Fatal("checkpoint verifier ran inside the write transaction")
		}
		if c.ID != "copy-a" || cp.ID != "cp-a" {
			t.Fatalf("verifier target = %s/%s", c.ID, cp.ID)
		}
		return nil
	})
	result, err := svc.Apply(context.Background(), checkpointCaller(), q)
	if err != nil {
		t.Fatalf("checkpoint.put: %v", err)
	}
	if calls != 1 {
		t.Fatalf("verifier calls = %d, want 1", calls)
	}
	if store.writeTxns != 1 || store.readTxns != 1 {
		t.Fatalf("transactions = write %d read %d, want one write and one read", store.writeTxns, store.readTxns)
	}
	if result.Archived {
		t.Fatal("fresh checkpoint was stored archived")
	}
	stored := store.states[q.LineageID]
	if _, ok := stored.Checkpoints["cp-a"]; !ok {
		t.Fatal("checkpoint metadata was not committed")
	}
	if stored.HistoryHead != EmptyHead() {
		t.Fatal("checkpoint.put moved the canonical history head")
	}
	if store.pins == 0 {
		t.Fatal("checkpoint CAS objects were not pinned in the commit transaction")
	}
}

// A legacy Store without a reader pool still verifies outside its transaction.
func TestCheckpointPutLegacyStoreStillVerifiesOutsideTransaction(t *testing.T) {
	store, _, q, _, _, _ := checkpointPutFixture(t)
	legacy := writeOnlyStore{core: store}
	calls := 0
	svc := newCheckpointService(legacy, func(_ context.Context, _ Copy, _ Checkpoint) error {
		calls++
		if store.writeActive {
			t.Fatal("fallback verifier ran inside the write transaction")
		}
		return nil
	})
	if _, err := svc.Apply(context.Background(), checkpointCaller(), q); err != nil {
		t.Fatalf("checkpoint.put: %v", err)
	}
	if calls != 1 {
		t.Fatalf("verifier calls = %d, want 1", calls)
	}
}

// A failed verification keeps the historical error semantics and commits nothing.
func TestCheckpointPutVerifierFailureCommitsNothing(t *testing.T) {
	store, _, q, _, _, _ := checkpointPutFixture(t)
	svc := newCheckpointService(store, func(context.Context, Copy, Checkpoint) error {
		return ErrConflict
	})
	if _, err := svc.Apply(context.Background(), checkpointCaller(), q); !errors.Is(err, ErrConflict) {
		t.Fatalf("checkpoint.put = %v, want ErrConflict", err)
	}
	if store.writeTxns != 0 {
		t.Fatalf("failed verification opened %d write transactions", store.writeTxns)
	}
	if _, ok := store.states[q.LineageID].Checkpoints["cp-a"]; ok {
		t.Fatal("failed verification persisted the checkpoint")
	}
	if store.pins != 0 {
		t.Fatal("failed verification pinned objects")
	}
}

// A stored "verified" label is not proof; without a verifier the pre-check answers
// ErrUnsupported before any write.
func TestCheckpointPutVerifiedLabelNeedsVerifier(t *testing.T) {
	store, _, q, _, _, _ := checkpointPutFixture(t)
	q.Checkpoint.Recoverability = "verified"
	svc := newCheckpointService(store, nil)
	if _, err := svc.Apply(context.Background(), checkpointCaller(), q); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("checkpoint.put = %v, want ErrUnsupported", err)
	}
	if store.writeTxns != 0 || store.pins != 0 {
		t.Fatalf("write txns %d pins %d, want none", store.writeTxns, store.pins)
	}
}

// A lease grant between the pre-check and the commit fences the write: the proof
// was made under authority that no longer exists.
func TestCheckpointPutLeaseChangeFencesCommit(t *testing.T) {
	store, _, q, _, _, _ := checkpointPutFixture(t)
	svc := newCheckpointService(store, func(_ context.Context, _ Copy, _ Checkpoint) error {
		// Simulate a concurrent grant: the epoch and lease claim move before the
		// short write transaction re-reads the state.
		state := store.states[q.LineageID]
		state.Epoch++
		claim := Claim{LeaseID: "lease-b", Epoch: state.Epoch, Runtime: q.Runtime, CopyID: q.Copy.ID}
		state.Lease = &Lease{Claim: claim, Mode: "managed", Base: state.HistoryHead, ExpiresAt: time.Now().Add(time.Minute)}
		state.IssuedClaims[claim.LeaseID] = claim
		store.states[state.ID] = state
		return nil
	})
	if _, err := svc.Apply(context.Background(), checkpointCaller(), q); !errors.Is(err, ErrFenced) {
		t.Fatalf("checkpoint.put after grant = %v, want ErrFenced", err)
	}
	if _, ok := store.states[q.LineageID].Checkpoints["cp-a"]; ok {
		t.Fatal("fenced checkpoint was committed")
	}
}

// TestCheckpointAuditVerifiesOutsideWriteTransaction covers the Git-only audit
// path: the code verifier runs outside the writer and the state transition is
// committed by the following short transaction.
func TestCheckpointAuditVerifiesOutsideWriteTransaction(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	runtime := Runtime{DeviceID: "dev-a", ID: "runtime-a", MachineID: "machine-a", Generation: 1}
	claim := Claim{LeaseID: "lease-a", Epoch: 1, Runtime: runtime, CopyID: "copy-a"}
	copy := Copy{ID: "copy-a", DeviceID: "dev-a", HomeID: "home-a", FileInstanceID: "file-a", NativeKey: "codex:session", LineageID: "lin-a"}
	checkpoint := Checkpoint{
		ID: "cp-a", Manifest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Claim: claim, Recoverability: "git_pending", CaptureMode: "quiesced",
		Workspace: &sessions.WorkspaceCheckpoint{},
		NativeCut: NativeCut{Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", AdapterVersion: "test-v1"},
	}
	state := State{
		ID: "lin-a", RepoKey: "git:host/org/repo", HistoryHead: EmptyHead(), Epoch: 1,
		Lease:        &Lease{Claim: claim, Mode: "managed", Base: EmptyHead(), ExpiresAt: now.Add(time.Minute)},
		IssuedClaims: map[string]Claim{claim.LeaseID: claim},
		Runs:         map[string]Run{},
		Checkpoints:  map[string]Checkpoint{checkpoint.ID: checkpoint},
	}
	store := newCheckpointVerifyStore(state, runtime)
	store.copies[copy.ID] = copy
	calls := 0
	svc := newCheckpointService(store, func(_ context.Context, c Copy, cp Checkpoint) error {
		calls++
		if store.writeActive {
			t.Fatal("audit verifier ran inside the write transaction")
		}
		if c.ID != copy.ID || cp.ID != checkpoint.ID {
			t.Fatalf("audit target = %s/%s", c.ID, cp.ID)
		}
		return nil
	})
	q := Request{Version: Version, Action: "checkpoint.audit", RequestID: "req-audit", LineageID: state.ID, Runtime: runtime, Copy: copy, Claim: claim, CheckpointID: checkpoint.ID, Stage: "verified"}
	if _, err := svc.Apply(context.Background(), checkpointCaller(), q); err != nil {
		t.Fatalf("checkpoint.audit: %v", err)
	}
	if calls != 1 {
		t.Fatalf("audit verifier calls = %d, want 1", calls)
	}
	if store.writeTxns != 1 {
		t.Fatalf("write transactions = %d, want one short commit", store.writeTxns)
	}
	if got := store.states[state.ID].Checkpoints[checkpoint.ID].Recoverability; got != "partial" {
		t.Fatalf("audited checkpoint recoverability = %q, want partial", got)
	}
}
