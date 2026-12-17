package lineage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// memStore is the smallest real Store that drives one Service.Apply lifecycle.
// It embeds a nil Transaction so any method this test path does not implement
// panics, which keeps a new production dependency visible instead of silently
// inventing storage. It exists so the connect-only end-to-end flow can run as a
// lineage unit test without importing the SQLite adapter.
type memStore struct {
	states     map[string]State
	copies     map[string]Copy
	runtimes   map[string]Runtime
	receipts   map[string]Receipt
	history    map[string][]string
	projects   map[string]Project
	workspaces map[string]ProjectWorkspace
}

func newMemStore(runtimes ...Runtime) *memStore {
	s := &memStore{
		states:     map[string]State{},
		copies:     map[string]Copy{},
		runtimes:   map[string]Runtime{},
		receipts:   map[string]Receipt{},
		history:    map[string][]string{},
		projects:   map[string]Project{},
		workspaces: map[string]ProjectWorkspace{},
	}
	for _, rt := range runtimes {
		s.runtimes[rt.DeviceID] = rt
	}
	return s
}

func (s *memStore) ProtocolTransaction(_ context.Context, fn func(Transaction) error) error {
	return fn(&memTx{store: s})
}

type memTx struct {
	Transaction
	store *memStore
}

func (t *memTx) Runtime(deviceID string) (Runtime, error) {
	rt, ok := t.store.runtimes[deviceID]
	if !ok {
		return Runtime{}, ErrMissing
	}
	return rt, nil
}

func (t *memTx) State(id string) (State, error) {
	state, ok := t.store.states[id]
	if !ok {
		return State{}, ErrMissing
	}
	return state, nil
}

func (t *memTx) PutState(state State) error {
	t.store.states[state.ID] = state
	return nil
}

func (t *memTx) Copy(id string) (Copy, error) {
	copy, ok := t.store.copies[id]
	if !ok {
		return Copy{}, ErrMissing
	}
	return copy, nil
}

func (t *memTx) PutCopy(copy Copy) error {
	t.store.copies[copy.ID] = copy
	return nil
}

func (t *memTx) Receipt(principal, action, requestID string) (Receipt, error) {
	receipt, ok := t.store.receipts[principal+"|"+action+"|"+requestID]
	if !ok {
		return Receipt{}, ErrMissing
	}
	return receipt, nil
}

func (t *memTx) PutReceipt(principal, action, requestID string, receipt Receipt) error {
	t.store.receipts[principal+"|"+action+"|"+requestID] = receipt
	return nil
}

func (t *memTx) States() ([]State, error) {
	out := make([]State, 0, len(t.store.states))
	for _, st := range t.store.states {
		out = append(out, st)
	}
	return out, nil
}

func (t *memTx) Copies() ([]Copy, error) {
	out := make([]Copy, 0, len(t.store.copies))
	for _, cp := range t.store.copies {
		out = append(out, cp)
	}
	return out, nil
}

func (t *memTx) WorkspaceCatalog() (WorkspaceCatalog, error) {
	return WorkspaceCatalog{Projects: t.store.projects, Workspaces: t.store.workspaces}, nil
}

func (t *memTx) PutWorkspaceCatalog(catalog WorkspaceCatalog) error {
	t.store.projects = catalog.Projects
	t.store.workspaces = catalog.Workspaces
	return nil
}

func (t *memTx) HeadAt(id string, records int64) (Head, error) {
	if records < 0 || records > int64(len(t.store.history[id])) {
		return Head{}, ErrMissing
	}
	head := EmptyHead()
	lines := t.store.history[id]
	var err error
	if head, err = Advance(head, lines[:records]); err != nil {
		return Head{}, err
	}
	return head, nil
}

func (t *memTx) Listening(string) ([]Listening, error) { return nil, nil }

// DeleteState lets handoff target compensation be tested without the SQLite
// adapter: it removes the lineage record the in-memory store models.
func (t *memTx) DeleteState(id string) error {
	delete(t.store.states, id)
	return nil
}

// connectOnlyFixture builds a lineage with no history, one registered runtime
// per device and one registered copy, exactly as the Runner's discovery pass
// would report it.
type connectOnlyFixture struct {
	t       *testing.T
	store   *memStore
	svc     *Service
	runtime Runtime
	copy    Copy
	seq     int
}

func newConnectOnlyFixture(t *testing.T) *connectOnlyFixture {
	t.Helper()
	rt := Runtime{DeviceID: "dev-a", ID: "rt-a", MachineID: "machine-a", Generation: 1}
	f := &connectOnlyFixture{t: t, store: newMemStore(rt), runtime: rt}
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	f.svc = New(f.store, Options{Now: func() time.Time { return now }})
	f.copy = Copy{ID: "copy-a", DeviceID: "dev-a", HomeID: "home-a", FileInstanceID: "file-a", NativeKey: "claude:session", LineageID: "lin-a"}
	return f
}

func (f *connectOnlyFixture) request(action string, caller Caller) Request {
	f.seq++
	return Request{
		Version: Version, Action: action, RequestID: "req-" + action + "-" + itoa(f.seq),
		LineageID: "lin-a", Runtime: f.runtime, Copy: f.copy,
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func (f *connectOnlyFixture) apply(caller Caller, q Request) (Result, error) {
	return f.svc.Apply(context.Background(), caller, q)
}

func (f *connectOnlyFixture) deviceCaller() Caller {
	return Caller{Principal: "device:dev-a", DeviceID: "dev-a", Repos: []string{"*"}}
}

func (f *connectOnlyFixture) adminCaller() Caller {
	return Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
}

func (f *connectOnlyFixture) state() State {
	f.t.Helper()
	return f.store.states["lin-a"]
}

// createConnectOnly creates the lineage with an explicit connect-only policy and
// registers the native copy, then observes it to obtain a lease.
func (f *connectOnlyFixture) createConnectOnly() (State, Claim) {
	f.t.Helper()
	q := f.request("lineage.create", f.adminCaller())
	q.RepoKey = "git:host/org/repo"
	q.TransportPolicy = TransportPolicyConnectOnly
	if _, err := f.apply(f.adminCaller(), q); err != nil {
		f.t.Fatalf("lineage.create connect-only: %v", err)
	}
	q = f.request("copy.register", f.deviceCaller())
	if _, err := f.apply(f.deviceCaller(), q); err != nil {
		f.t.Fatalf("copy.register: %v", err)
	}
	q = f.request("observer.register", f.deviceCaller())
	q.WantLease = true
	q.Base, q.LocalHead = EmptyHead(), EmptyHead()
	res, err := f.apply(f.deviceCaller(), q)
	if err != nil {
		f.t.Fatalf("observer.register: %v", err)
	}
	if res.State == nil || res.State.Lease == nil {
		f.t.Fatal("observer.register granted no lease")
	}
	return *res.State, res.State.Lease.Claim
}

// runConnectOnly reserves, binds and activates one managed Run.
func (f *connectOnlyFixture) runConnectOnly(claim Claim, copyID string) (State, Claim) {
	f.t.Helper()
	q := f.request("start.reserve", f.deviceCaller())
	q.RunID, q.ReservationID, q.Claim = "run-a", "reservation-a", claim
	q.ExpectedHead = f.state().HistoryHead
	if _, err := f.apply(f.deviceCaller(), q); err != nil {
		f.t.Fatalf("start.reserve: %v", err)
	}
	q = f.request("lease.upgrade", f.deviceCaller())
	q.RunID, q.ReservationID, q.Claim = "run-a", "reservation-a", claim
	q.SessionAcquired, q.ProcessHandle = "yes", "job-a"
	res, err := f.apply(f.deviceCaller(), q)
	if err != nil {
		f.t.Fatalf("lease.upgrade: %v", err)
	}
	if res.State == nil || res.State.Lease == nil {
		f.t.Fatal("lease.upgrade produced no lease")
	}
	state := *res.State
	if state.Runs["run-a"].State != "running" || state.Lease.RunID != "run-a" {
		f.t.Fatalf("run not running: %+v", state.Runs["run-a"])
	}
	return state, state.Lease.Claim
}

func (f *connectOnlyFixture) stopConnectOnly(claim Claim, state State) State {
	f.t.Helper()
	active := uint32(0)
	evidence := &Evidence{
		ID: "evidence-a", RunID: "run-a", EpochAtStop: state.Runs["run-a"].Epoch,
		Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &active,
		FinalHistory: state.HistoryHead, HistoryUnsynced: true,
	}
	q := f.request("stop.evidence", f.deviceCaller())
	q.RunID, q.Claim, q.Evidence = "run-a", claim, evidence
	res, err := f.apply(f.deviceCaller(), q)
	if err != nil {
		f.t.Fatalf("stop.evidence: %v", err)
	}
	if res.State == nil {
		f.t.Fatal("stop.evidence returned no state")
	}
	return *res.State
}

// TestConnectOnlyCreateRunStopUploadsNothing is the P0-4 end-to-end proof: a
// connect-only lineage created with the transport policy runs and stops without
// a single history batch or cloud checkpoint. The Hub refuses both uploads and a
// manually requested checkpoint/fork with a typed business error.
func TestConnectOnlyCreateRunStopUploadsNothing(t *testing.T) {
	f := newConnectOnlyFixture(t)
	created, claim := f.createConnectOnly()
	if created.TransportPolicy != TransportPolicyConnectOnly || created.TransportPolicyVersion != TransportPolicyVersion {
		t.Fatalf("created lineage did not persist the policy: %+v", created)
	}
	if !created.ConnectOnly() {
		t.Fatal("created lineage is not connect-only")
	}
	state, claim := f.runConnectOnly(claim, f.copy.ID)
	if run := state.Runs["run-a"]; NormalizeTransportPolicy(run.TransportPolicy) != TransportPolicyConnectOnly {
		t.Fatalf("Run did not freeze the policy: %+v", run)
	}

	// Every content upload is refused before it can touch the history chain.
	batch := f.request("history.batch", f.deviceCaller())
	batch.RunID, batch.Claim, batch.BatchID = "run-a", claim, "batch-a"
	batch.ExpectedHead = state.HistoryHead
	batch.Lines = []string{`{"messages":[]}` + "\n"}
	batch.ResultingHead, _ = Advance(batch.ExpectedHead, batch.Lines)
	if _, err := f.apply(f.deviceCaller(), batch); !errors.Is(err, ErrTransportPolicy) {
		t.Fatalf("history.batch on connect-only = %v, want ErrTransportPolicy", err)
	}
	checkpoint := f.request("checkpoint.put", f.deviceCaller())
	checkpoint.RunID, checkpoint.Claim = "run-a", claim
	checkpoint.Checkpoint = &Checkpoint{
		ID: "cp-a", Manifest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		CaptureMode: "live", Recoverability: "partial", Claim: claim,
	}
	if _, err := f.apply(f.deviceCaller(), checkpoint); !errors.Is(err, ErrTransportPolicy) {
		t.Fatalf("checkpoint.put on connect-only = %v, want ErrTransportPolicy", err)
	}
	if len(f.store.history["lin-a"]) != 0 {
		t.Fatal("a refused upload wrote history lines")
	}
	if len(f.state().Checkpoints) != 0 {
		t.Fatal("a refused checkpoint was persisted")
	}

	// Manual cloud checkpoint and fork are also refused, not merely empty.
	if _, err := f.svc.RequestCheckpoint(context.Background(), f.adminCaller(), "lin-a", "checkpoint-request-a", ""); !errors.Is(err, ErrTransportPolicy) {
		t.Fatalf("RequestCheckpoint on connect-only = %v, want ErrTransportPolicy", err)
	}
	if _, err := f.svc.ForkSession(context.Background(), f.adminCaller(), "lin-a", "fork-a", ""); !errors.Is(err, ErrTransportPolicy) {
		t.Fatalf("ForkSession on connect-only = %v, want ErrTransportPolicy", err)
	}

	stopped := f.stopConnectOnly(claim, state)
	run := stopped.Runs["run-a"]
	if run.State != "stopped" || run.Evidence == nil || !run.Evidence.HistoryUnsynced {
		t.Fatalf("connect-only stop did not record the non-migratable history marker: %+v", run)
	}
	if stopped.HistoryHead != EmptyHead() {
		t.Fatal("a connect-only stop moved the Hub history head")
	}
	if stopped.Lease == nil || stopped.Lease.Mode != "observed" || stopped.Lease.RunID != "" {
		t.Fatalf("connect-only stop did not retain observation: %+v", stopped.Lease)
	}
}

// TestConnectOnlyStopRejectsCheckpointAndMarksUnsynced pins the Hub-side stop
// rules: no checkpoint may be attached, and evidence that omitted the marker is
// recorded as unsynced so restore/handoff cannot treat it as migratable.
func TestConnectOnlyStopRejectsCheckpointAndMarksUnsynced(t *testing.T) {
	f := newConnectOnlyFixture(t)
	_, claim := f.createConnectOnly()
	state, claim := f.runConnectOnly(claim, f.copy.ID)
	active := uint32(0)
	base := Evidence{
		ID: "evidence-a", RunID: "run-a", EpochAtStop: state.Runs["run-a"].Epoch,
		Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &active,
		FinalHistory: state.HistoryHead,
	}
	withCheckpoint := base
	withCheckpoint.CheckpointID = "cp-a"
	q := f.request("stop.evidence", f.deviceCaller())
	q.RunID, q.Claim = "run-a", claim
	q.Evidence = &withCheckpoint
	if _, err := f.apply(f.deviceCaller(), q); !errors.Is(err, ErrConflict) {
		t.Fatalf("connect-only stop with checkpoint = %v, want ErrConflict", err)
	}

	// A client that omitted HistoryUnsynced still gets the durable marker.
	unmarked := base
	unmarked.ID = "evidence-b"
	q = f.request("stop.evidence", f.deviceCaller())
	q.RunID, q.Claim, q.Evidence = "run-a", claim, &unmarked
	res, err := f.apply(f.deviceCaller(), q)
	if err != nil {
		t.Fatalf("connect-only stop: %v", err)
	}
	if run := res.State.Runs["run-a"]; run.Evidence == nil || !run.Evidence.HistoryUnsynced {
		t.Fatalf("stop evidence was not marked unsynced: %+v", run)
	}
}

// TestLineageCreateRejectsInvalidTransportPolicy pins that an unknown policy is a
// validation error, never a silent fallback to sync.
func TestLineageCreateRejectsInvalidTransportPolicy(t *testing.T) {
	f := newConnectOnlyFixture(t)
	q := f.request("lineage.create", f.adminCaller())
	q.RepoKey = "git:host/org/repo"
	q.TransportPolicy = "connect_only"
	if _, err := f.apply(f.adminCaller(), q); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown policy = %v, want ErrInvalid", err)
	}
	if _, ok := f.store.states["lin-a"]; ok {
		t.Fatal("an invalid policy created a lineage row")
	}
}

// TestLineageCreatePersistsExplicitSyncPolicy keeps the empty-value legacy
// representation for Hub-created lineages while honoring an explicit request.
func TestLineageCreatePersistsExplicitSyncPolicy(t *testing.T) {
	f := newConnectOnlyFixture(t)
	q := f.request("lineage.create", f.adminCaller())
	q.RepoKey = "git:host/org/repo"
	q.TransportPolicy = TransportPolicySync
	if _, err := f.apply(f.adminCaller(), q); err != nil {
		t.Fatalf("lineage.create sync: %v", err)
	}
	state := f.state()
	if state.TransportPolicy != TransportPolicySync || state.TransportPolicyVersion != TransportPolicyVersion {
		t.Fatalf("explicit sync policy not persisted: %+v", state)
	}
	if state.ConnectOnly() {
		t.Fatal("explicit sync lineage read as connect-only")
	}
}

// TestInitReserveFreezesTransportPolicy pins DecideInit: a hub-style
// initialization Run freezes the session policy before it starts.
func TestInitReserveFreezesTransportPolicy(t *testing.T) {
	state := State{ID: "lin-a", RepoKey: "git:repo", HistoryHead: EmptyHead(),
		TransportPolicy: TransportPolicyConnectOnly, TransportPolicyVersion: TransportPolicyVersion,
		Runs: map[string]Run{}}
	q := Request{Action: "init.reserve", RunID: "run-a", Runtime: Runtime{DeviceID: "dev-a"}}
	in := InitInputs{Caller: Caller{Principal: "admin", Admin: true}, AllowRecovery: func(string) bool { return true }, Now: time.Now()}
	decision, handled, err := DecideInit(state, q, in)
	if err != nil || !handled {
		t.Fatalf("init.reserve = handled %v err %v", handled, err)
	}
	if got := decision.State.Runs["run-a"].TransportPolicy; got != TransportPolicyConnectOnly {
		t.Fatalf("init Run policy = %q, want connect-only", got)
	}
}
