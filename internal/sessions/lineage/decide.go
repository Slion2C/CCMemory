package lineage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"agentrepo/internal/sessions"
)

// DecideWorkspace handles workspace and worktree reports that only mutate one
// Run. It returns a new State and never touches the store. handled is false for
// actions that still need the transactional transition path.
//
// The State's Runs map is copied before mutation, so a rejected or partially
// applied decision cannot alter the caller's aggregate.
func DecideWorkspace(state State, q Request) (State, bool, error) {
	switch q.Action {
	case "workspace.aborted":
		next, run, ok := cloneRun(state, q.RunID)
		if !ok || run.Runtime.DeviceID != q.Runtime.DeviceID || run.AbortIntegration != "pending" || (q.Stage != "done" && q.Stage != "failed") {
			return State{}, true, ErrConflict
		}
		run.AbortIntegration = q.Stage
		run.AbortMessage = q.Detail
		next.Runs[q.RunID] = run
		return next, true, nil
	case "workspace.integration":
		next, run, ok := cloneRun(state, q.RunID)
		if !ok || run.Runtime != q.Runtime || run.State != "pending" || q.Integration == nil {
			return State{}, true, ErrConflict
		}
		if len(q.Integration.Message) > 8192 || len(q.Integration.Conflicts) > 10000 {
			return State{}, true, ErrConflict
		}
		run.Integration = q.Integration
		next.Runs[q.RunID] = run
		return next, true, nil
	case "worktree.report":
		next, run, ok := cloneRun(state, q.RunID)
		w := q.Worktree
		if !ok || run.Runtime.DeviceID != q.Runtime.DeviceID || w == nil || len(w.RepositoryPath) > 4096 || len(w.Path) > 4096 || w.Path == "" {
			return State{}, true, ErrConflict
		}
		if run.Worktree == nil {
			if run.State != "pending" || w.Status != "restored" || state.Checkpoints[w.CheckpointID].Workspace == nil {
				return State{}, true, ErrConflict
			}
		} else {
			if run.Worktree.Bound != w.Bound || run.Worktree.RepositoryPath != w.RepositoryPath || run.Worktree.Path != w.Path || run.Worktree.CheckpointID != w.CheckpointID {
				return State{}, true, ErrConflict
			}
			switch w.Status {
			case "restored":
				if run.State != "pending" {
					return State{}, true, ErrConflict
				}
			case "clean", "modified", "blocked", "removed":
			default:
				return State{}, true, ErrConflict
			}
			pendingCleanup := run.Worktree.Status == "cleanup_requested" || run.Worktree.Status == "discard_requested"
			if run.Worktree.Status == "removed" || (w.Status == "removed" && !pendingCleanup) || (pendingCleanup && w.Status != "blocked" && w.Status != "removed") {
				return State{}, true, ErrConflict
			}
		}
		run.Worktree = w
		next.Runs[q.RunID] = run
		return next, true, nil
	}
	return State{}, false, nil
}

// Effect is a store mutation produced by a decision. The caller applies it in
// the transaction that surrounded the decision.
type Effect struct {
	Unpin        *UnpinEffect
	Audit        *AuditEffect
	PutCatalog   *CatalogEffect
	PutCopy      *CopyEffect
	PutListening []Listening
	Append       *AppendEffect
	PutReceipt   *ReceiptEffect
	Verify       *VerifyEffect
	Pin          *PinEffect
	PutState     *PutStateEffect
	ForkHistory  *ForkHistoryEffect
	PinLive      *PinLiveEffect
	AppendLive   *AppendLiveEffect
	PutLiveHead  *PutLiveHeadEffect
	PutLiveBatch *PutLiveBatchEffect
}

type PinLiveEffect struct {
	State   State
	Kind    string
	BatchID string
	SHAs    []string
}

type AppendLiveEffect struct {
	LineageID string
	Items     []LiveItem
}

type PutLiveHeadEffect struct {
	Head LiveHead
}

type PutLiveBatchEffect struct {
	LineageID string
	Kind      string
	BatchID   string
	Receipt   Receipt
}

// PutStateEffect persists one full aggregate state.
type PutStateEffect struct {
	State State
}

// ForkHistoryEffect copies the canonical history prefix into the child.
type ForkHistoryEffect struct {
	Source string
	Child  string
	Head   Head
}

// VerifyEffect validates a checkpoint binding before it is persisted.
type VerifyEffect struct {
	Copy       Copy
	Checkpoint Checkpoint
	Required   bool
}

// PinEffect retains the checkpoint's CAS references.
type PinEffect struct {
	State      State
	Copy       Copy
	Checkpoint Checkpoint
}

// AppendEffect appends complete history lines and returns the event.
type AppendEffect struct {
	LineageID string
	Expected  Head
	Lines     []string
}

// ReceiptEffect persists the idempotency receipt for one batch.
type ReceiptEffect struct {
	Key     string
	Action  string
	BatchID string
	Receipt Receipt
}

// UnpinEffect releases the CAS references owned by one workspace checkpoint.
type UnpinEffect struct {
	State      State
	Checkpoint Checkpoint
}

// AuditEffect asks the caller to verify the Git binding for one checkpoint
// before the new state is persisted.
type AuditEffect struct {
	Checkpoint Checkpoint
}

// CatalogEffect persists a workspace catalog snapshot after a binding change.
type CatalogEffect struct {
	Catalog WorkspaceCatalog
}

// CopyEffect persists one registered physical copy.
type CopyEffect struct {
	Copy Copy
}

// Decision is a pure state transition plus the effects it requires.
type Decision struct {
	State   State
	Effects []Effect
	Result  Result
}

// DecideCheckpoint handles checkpoint reports that only mutate the checkpoint
// aggregate. handled is false for actions that still need transition.
// DecideWorkspaceBind handles the catalog-dependent workspace bind. The caller
// supplies the current catalog and persists the returned snapshot.
func DecideWorkspaceBind(state State, q Request, catalog WorkspaceCatalog, now time.Time) (Decision, bool, error) {
	if q.Action != "workspace.bind" {
		return Decision{}, false, nil
	}
	run, ok := state.Runs[q.RunID]
	if !ok || run.State != "pending" || run.Runtime != q.Runtime || run.Origin != "hub" || q.WorkspacePath == "" || len(q.WorkspacePath) > 4096 || strings.ContainsAny(q.WorkspacePath, "\x00\r\n") {
		return Decision{}, true, ErrConflict
	}
	next := state
	next.Runs = cloneRuns(state.Runs)
	next.DeviceWorkspaces = cloneStrings(state.DeviceWorkspaces)
	next.WorkspaceBindings = cloneStrings(state.WorkspaceBindings)
	if next.DeviceWorkspaces == nil {
		next.DeviceWorkspaces = map[string]string{}
	}
	next.DeviceWorkspaces[q.Runtime.DeviceID] = q.WorkspacePath
	var effects []Effect
	if catalog.Workspaces == nil {
		catalog.Workspaces = map[string]ProjectWorkspace{}
	}
	if p, ok := catalog.Projects[next.ProjectID]; ok {
		w := registerWorkspace(&catalog, p, q.Runtime.DeviceID, q.WorkspacePath, now)
		if w.ProjectID != p.ID {
			return Decision{}, true, ErrConflict
		}
		run.WorkspaceID = w.ID
		next.Runs[q.RunID] = run
		if next.WorkspaceBindings == nil {
			next.WorkspaceBindings = map[string]string{}
		}
		if run.WorkspaceMode == "default" || (run.WorkspaceMode == "bound" && !run.CreateWorkspace && run.RequestedWorkspacePath == "" && next.WorkspaceBindings[q.Runtime.DeviceID] == "") {
			next.WorkspaceBindings[q.Runtime.DeviceID] = ""
		} else {
			next.WorkspaceBindings[q.Runtime.DeviceID] = w.ID
		}
		effects = append(effects, Effect{PutCatalog: &CatalogEffect{Catalog: catalog}})
	}
	return Decision{State: next, Effects: effects}, true, nil
}

// ReserveInputs carries the reads start.reserve needs for a Hub-origin run.
type ReserveInputs struct {
	Caller        Caller
	AllowRecovery func(string) bool
	Now           time.Time
	Bound         Copy
	BoundOK       bool
	Listening     []Listening
	AutoListen    bool
}

// DecideReserve reserves a starting Run. For Hub-origin runs the caller also
// supplies the physical copy and discovery rows that become effects.
func DecideReserve(state State, q Request, in ReserveInputs) (Decision, bool, error) {
	if q.Action != "start.reserve" {
		return Decision{}, false, nil
	}
	if !validID(q.RunID) || !validID(q.ReservationID) || state.Reservation != nil || q.ExpectedHead != state.HistoryHead {
		return Decision{}, true, ErrConflict
	}
	// The caller supplies the registered copy descriptor when it has one. The
	// request body must never name an unregistered target.
	copyID := q.Copy.ID
	if in.BoundOK {
		copyID = in.Bound.ID
	}
	run, exists := state.Runs[q.RunID]
	if exists {
		if run.State != "pending" || state.CurrentRun != run.ID || run.Runtime != q.Runtime || (run.CopyID != "" && run.CopyID != copyID) || run.Epoch != 0 || run.Evidence != nil {
			return Decision{}, true, ErrConflict
		}
	}
	next := cloneRunState(state)
	p := &Reservation{ID: q.ReservationID, RunID: q.RunID, Runtime: q.Runtime, CopyID: copyID, ExpectedHead: state.HistoryHead, CheckpointID: q.CheckpointID, ExpiresAt: in.Now.Add(reservationDuration)}
	if state.Lease != nil {
		if err := owns(&next, q); err != nil {
			return Decision{}, true, err
		}
		if next.Lease.Mode != "observed" {
			return Decision{}, true, ErrConflict
		}
		claim := next.Lease.Claim
		p.Observed = &claim
		// An observed lease only proves the owner's native copy is still being
		// watched. A start on a different device/copy cannot resume that copy and
		// therefore needs the same checkpoint coverage as a normal new owner;
		// otherwise a lagging start could acquire execution from a stale snapshot.
		if claim.Runtime.DeviceID != q.Runtime.DeviceID || claim.CopyID != copyID {
			if err := CheckRestoreCheckpoint(&next, q.CheckpointID); err != nil {
				return Decision{}, true, err
			}
		}
	} else if state.HistoryHead != EmptyHead() && !localNativeCopy(state, q.Runtime, copyID) {
		// A start on the Runner that already owns the bound native copy can
		// resume it directly. Every other start needs a checkpoint covering
		// the current HistoryHead; otherwise the caller must upload one first.
		if err := CheckRestoreCheckpoint(&next, q.CheckpointID); err != nil {
			return Decision{}, true, err
		}
	}
	for _, r := range state.Runs {
		if r.State != "stop_unknown" {
			continue
		}
		// Coverage was checked above. An unproven old process requires explicit
		// recovery and repository policy approval, including workspace restores.
		if r.Runtime == q.Runtime && r.CopyID == copyID && p.Observed != nil {
			continue
		}
		if !in.AllowRecovery(state.RepoKey) {
			return Decision{}, true, ErrForbidden
		}
		if !in.Caller.Admin || !q.RecoveryConfirmed {
			return Decision{}, true, ErrRecoveryConfirmation
		}
	}
	next.Reservation = p
	if exists {
		run.State, run.CopyID, run.SessionAcquired = "starting", copyID, "unknown"
	} else {
		run = Run{ID: q.RunID, Runtime: q.Runtime, CopyID: copyID, State: "starting", SessionAcquired: "unknown"}
	}
	run.TransportPolicy = NormalizeTransportPolicy(state.TransportPolicy)
	next.Runs[q.RunID] = run
	next.CurrentRun = q.RunID
	next.UpdatedAt = in.Now
	var effects []Effect
	if run.Origin == "hub" {
		if !in.BoundOK {
			return Decision{}, true, ErrConflict
		}
		c := in.Bound
		next.DeviceCopies = cloneStrings(state.DeviceCopies)
		if next.DeviceCopies == nil {
			next.DeviceCopies = map[string]string{}
		}
		next.DeviceCopies[c.DeviceID] = c.ID
		rows := make([]Listening, 0, len(in.Listening))
		for _, row := range in.Listening {
			if row.LineageID != state.ID && row.CopyID != c.ID {
				continue
			}
			matched := row.CopyID == c.ID || row.ID == c.ID
			row.Selected = in.AutoListen && matched
			if matched {
				row.LineageID, row.CopyID = state.ID, c.ID
			}
			rows = append(rows, row)
		}
		if len(rows) > 0 {
			effects = append(effects, Effect{PutListening: rows})
		}
	}
	return Decision{State: next, Effects: effects}, true, nil
}

// DecideLivePublish validates one live batch. existing is the durable receipt
// for the same batch ID; head is the current live head, and owned checks CAS
// ownership inside the caller's transaction.
func DecideLivePublish(state State, q Request, copy Copy, existing *Receipt, head LiveHead, headExists bool, owned func(sha string, size int64, kind string) (bool, error), headAt func(int64) (Head, error), now time.Time) (Decision, bool, error) {
	if q.Action != "live.publish" {
		return Decision{}, false, nil
	}
	l := q.Live
	if l == nil || !validID(l.BatchID) || !validKind(l.Kind) || !validFenceMode(l.FenceMode) {
		return Decision{}, true, ErrConflict
	}
	if l.Object.Size != int64(len(l.Manifest)) || l.Object.Size <= 0 || l.Object.Size > maxLiveManifest || !ValidHash(l.Object.SHA256) {
		return Decision{}, true, ErrConflict
	}
	if sum := sha256.Sum256(l.Manifest); hex.EncodeToString(sum[:]) != l.Object.SHA256 {
		return Decision{}, true, ErrConflict
	}
	if (!l.Rebase && l.BaselineCheckpointID != "") || (l.Rebase && l.BaselineCheckpointID == "" && l.Kind == KindDelta) {
		return Decision{}, true, ErrConflict
	}
	batch := q
	batch.RequestID, batch.RequestHash = "", ""
	digest := HashRequest(batch)
	if existing != nil {
		if existing.Hash != digest {
			return Decision{}, true, ErrConflict
		}
		return Decision{State: state, Result: replayReceiptResult(*existing, state)}, true, nil
	}
	if state.Lease == nil {
		return Decision{}, true, ErrFenced
	}
	if q.RunID != "" {
		run, ok := state.Runs[q.RunID]
		if state.Lease.RunID != q.RunID || state.CurrentRun != q.RunID || !ok || run.Runtime != q.Runtime || run.CopyID != copy.ID {
			return Decision{}, true, ErrFenced
		}
		if run.State != "running" && run.State != "stopping" {
			return Decision{}, true, ErrConflict
		}
	} else if state.Lease.Mode != "observed" || state.Lease.RunID != "" {
		return Decision{}, true, ErrFenced
	}
	// The anchor is the canonical head that the manifest fence must name. Exact
	// mode requires ExpectedHead to be the current tip. Prefix mode accepts any
	// canonical record of this lineage, so canonical history may advance between
	// planning and publishing. Neither mode moves the canonical head.
	anchor := state.HistoryHead
	if l.FenceMode == LiveFenceModePrefix {
		member, err := prefixAt(headAt, state.ID, q.ExpectedHead)
		if err != nil {
			return Decision{}, true, err
		}
		if !member {
			return Decision{}, true, ErrConflict
		}
		anchor = q.ExpectedHead
	} else if q.ExpectedHead != state.HistoryHead {
		return Decision{}, true, ErrConflict
	}
	if !headExists {
		head = LiveHead{LineageID: state.ID, CopyID: copy.ID, Kind: l.Kind}
	}
	var next LiveHead
	var items []LiveItem
	var needs []objectRef
	var err error
	if l.Kind == KindProjection {
		next, items, needs, err = projectionPublish(&state, copy, l, head, headExists, anchor)
	} else {
		next, items, needs, err = deltaPublish(&state, copy, l, head, headExists, anchor)
	}
	if err != nil {
		return Decision{}, true, err
	}
	needs = append([]objectRef{{sha: l.Object.SHA256, size: l.Object.Size, kind: manifestKind(l.Kind)}}, needs...)
	for _, ref := range needs {
		ok, err := owned(ref.sha, ref.size, ref.kind)
		if err != nil {
			return Decision{}, true, err
		}
		if !ok {
			return Decision{}, true, ErrConflict
		}
	}
	shas := make([]string, 0, len(needs))
	for _, ref := range needs {
		shas = append(shas, ref.sha)
	}
	result := Result{Live: &LiveReceipt{
		Kind: l.Kind, BatchID: l.BatchID, Authority: authorityOf(l.Kind),
		Generation: next.Generation, Offset: next.Offset, Records: next.Records, Hash: next.Hash, Items: len(items),
	}}
	return Decision{
		State:  state,
		Result: result,
		Effects: []Effect{
			{PinLive: &PinLiveEffect{State: state, Kind: l.Kind, BatchID: l.BatchID, SHAs: shas}},
			{AppendLive: &AppendLiveEffect{LineageID: state.ID, Items: items}},
			{PutLiveHead: &PutLiveHeadEffect{Head: next}},
			{PutLiveBatch: &PutLiveBatchEffect{LineageID: state.ID, Kind: l.Kind, BatchID: l.BatchID, Receipt: Receipt{Hash: digest}}},
		},
	}, true, nil
}

// DecideFork creates a child lineage and re-binds the physical copy. stateAt
// and copyAt are read closures; every mutation is returned as an effect.
func DecideFork(state State, q Request, copy Copy, caller Caller, now time.Time, stateAt func(string) (State, error), copyAt func(string) (Copy, error), headAt func(int64) (Head, error), listening []Listening, agents AgentLookup) (Decision, bool, error) {
	if q.Action != "fork.create" && q.Action != "branch.capture" {
		return Decision{}, false, nil
	}
	if state.HiddenBranch() {
		return Decision{}, true, ErrConflict
	}
	if !validID(q.ForkID) || !validID(q.ForkCopyID) || q.ForkID == state.ID || q.ForkCopyID == copy.ID {
		return Decision{}, true, ErrConflict
	}
	if state.Lease != nil && state.Lease.CopyID == copy.ID {
		return Decision{}, true, ErrConflict
	}
	if state.Reservation != nil && state.Reservation.CopyID == copy.ID {
		return Decision{}, true, ErrConflict
	}
	cp, ok := state.Checkpoints[q.CheckpointID]
	for _, run := range state.Runs {
		if run.State == "stop_unknown" && hasWorkspaceCheckpoint(state) {
			return Decision{}, true, ErrConflict
		}
	}
	if q.CheckpointID != "" && (!ok || cp.Archived || (cp.Workspace != nil && !CanAttemptRestore(cp)) || cp.CoversThrough != q.Base) {
		return Decision{}, true, ErrConflict
	}
	if q.CheckpointID == "" {
		ok, err := prefixWith(headAt, state.ID, q.Base)
		if err != nil {
			return Decision{}, true, err
		}
		if !ok {
			return Decision{}, true, ErrConflict
		}
		cp.CoversThrough = q.Base
	}
	if q.HistoryGap && !caller.Admin {
		return Decision{}, true, ErrForbidden
	}
	if _, err := stateAt(q.ForkID); !errors.Is(err, ErrMissing) {
		if err != nil {
			return Decision{}, true, err
		}
		return Decision{}, true, ErrConflict
	}
	if _, err := copyAt(q.ForkCopyID); !errors.Is(err, ErrMissing) {
		if err != nil {
			return Decision{}, true, err
		}
		return Decision{}, true, ErrConflict
	}
	parent := cloneRunState(state)
	if err := inheritForkMetadataAt(&parent, stateAt); err != nil {
		return Decision{}, true, err
	}
	title, agent := sessionMetadata(parent, agents)
	child := State{ID: q.ForkID, RepoKey: parent.RepoKey, Title: title + "（分支）", Agent: agent, UpdatedAt: now, HistoryHead: cp.CoversThrough, Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{cp.ID: cp}, IssuedClaims: map[string]Claim{}, Parent: &Parent{Kind: ParentKindFork, LineageID: parent.ID, CheckpointID: cp.ID, Head: cp.CoversThrough}, HistoryGap: q.HistoryGap, Open: true}
	if q.Action == "branch.capture" || !caller.Admin {
		child.Branch = &CheckpointBranch{Status: "pending", DeviceID: copy.DeviceID, CreatedAt: now}
		child.CheckpointRequest = &CheckpointRequest{ID: newID(), DeviceID: copy.DeviceID, CreatedAt: now}
	}
	child.ProjectID = parent.ProjectID
	if path := parent.DeviceWorkspaces[copy.DeviceID]; path != "" {
		child.DeviceWorkspaces = map[string]string{copy.DeviceID: path}
	}
	if id := parent.WorkspaceBindings[copy.DeviceID]; id != "" {
		child.WorkspaceBindings = map[string]string{copy.DeviceID: id}
	}
	if q.CheckpointID == "" {
		child.Checkpoints = map[string]Checkpoint{}
	}
	childCopy := copy
	childCopy.ID, childCopy.LineageID = q.ForkCopyID, child.ID
	if child.DeviceCopies == nil {
		child.DeviceCopies = map[string]string{}
	}
	child.DeviceCopies[copy.DeviceID] = childCopy.ID
	rows := make([]Listening, 0, len(listening))
	for _, row := range listening {
		if row.CopyID == copy.ID || row.ID == copy.ID {
			row.CopyID, row.LineageID, row.Selected = childCopy.ID, child.ID, true
		}
		if row.LineageID != child.ID && row.CopyID != childCopy.ID {
			continue
		}
		row.Selected = row.CopyID == childCopy.ID || row.ID == childCopy.ID
		if row.Selected {
			row.CopyID, row.LineageID = childCopy.ID, child.ID
		}
		rows = append(rows, row)
	}
	cleared := copy
	cleared.LineageID = ""
	effects := []Effect{
		{PutState: &PutStateEffect{State: child}},
		{ForkHistory: &ForkHistoryEffect{Source: parent.ID, Child: child.ID, Head: cp.CoversThrough}},
		{PutCopy: &CopyEffect{Copy: cleared}},
		{PutCopy: &CopyEffect{Copy: childCopy}},
	}
	if len(rows) > 0 {
		effects = append(effects, Effect{PutListening: rows})
	}
	if parent.DeviceCopies[copy.DeviceID] == copy.ID {
		delete(parent.DeviceCopies, copy.DeviceID)
	}
	q.Copy.ID = childCopy.ID
	grant(&child, q, "observed", now)
	refreshRestorable(&child)
	effects = append(effects, Effect{PutState: &PutStateEffect{State: child}})
	if q.CheckpointID != "" {
		effects = append(effects, Effect{Pin: &PinEffect{State: child, Copy: Copy{DeviceID: cp.Claim.Runtime.DeviceID, NativeKey: copy.NativeKey}, Checkpoint: cp}})
	}
	return Decision{State: parent, Effects: effects, Result: Result{State: &child, Copy: &childCopy, Content: "fork", Authority: "claim"}}, true, nil
}

func inheritForkMetadataAt(state *State, stateAt func(string) (State, error)) error {
	parent := state.Parent
	seen := map[string]bool{state.ID: true}
	for parent != nil && (state.Agent == "" || state.Title == "") {
		if seen[parent.LineageID] {
			break
		}
		seen[parent.LineageID] = true
		source, err := stateAt(parent.LineageID)
		if errors.Is(err, ErrMissing) {
			break
		}
		if err != nil {
			return err
		}
		if state.Agent == "" {
			state.Agent = source.Agent
		}
		if state.Title == "" && source.Title != "" {
			state.Title = source.Title + "（分支）"
		}
		parent = source.Parent
	}
	return nil
}

// DecideCheckpointPut validates one checkpoint and returns the state plus the
// verify/pin effects. headAt reads a durable history head.
func DecideCheckpointPut(state State, q Request, bound Copy, headAt func(int64) (Head, error), now time.Time) (Decision, bool, error) {
	if q.Action != "checkpoint.put" {
		return Decision{}, false, nil
	}
	if q.Checkpoint == nil {
		return Decision{}, true, ErrConflict
	}
	cp := *q.Checkpoint
	if !cp.CoversThrough.Valid() {
		return Decision{}, true, ErrConflict
	}
	if !validID(cp.ID) || !ValidHash(cp.Manifest) || cp.Claim != q.Claim || cp.Claim.Runtime != q.Runtime || cp.Claim.CopyID != bound.ID {
		return Decision{}, true, ErrConflict
	}
	if cp.Recoverability != "partial" && cp.Recoverability != "verified" {
		return Decision{}, true, ErrConflict
	}
	if cp.CaptureMode != "live" && cp.CaptureMode != "quiesced" {
		return Decision{}, true, ErrConflict
	}
	if cp.NativeCut.Offset < 0 || cp.NativeCut.Records < 0 || !ValidHash(cp.NativeCut.Hash) || !validID(cp.NativeCut.AdapterVersion) {
		return Decision{}, true, ErrConflict
	}
	if cp.Claim.Epoch <= 0 || cp.Claim.Epoch > state.Epoch {
		return Decision{}, true, ErrFenced
	}
	next := cloneRunState(state)
	if existing, exists := state.Checkpoints[cp.ID]; exists {
		if existing.Recoverability == "deleting" || !SameCheckpointContent(existing, cp) {
			return Decision{}, true, ErrConflict
		}
		if !existing.Archived && q.CheckpointRequestID != "" && next.CheckpointRequest != nil && next.CheckpointRequest.ID == q.CheckpointRequestID {
			next.CheckpointRequest = nil
		}
		if owns(&next, q) == nil {
			next.CheckpointSync = nil
		}
		linkStoppedCheckpoint(&next, bound, existing)
		refreshRestorable(&next)
		return Decision{State: next, Result: Result{Archived: existing.Archived}}, true, nil
	}
	cp.Archived = owns(&next, q) != nil
	sameObserver := next.Lease != nil && next.Lease.Mode == "observed" && next.Lease.Runtime == cp.Claim.Runtime && next.Lease.CopyID == bound.ID
	idleFinal := (next.Lease == nil && next.Epoch == cp.Claim.Epoch) || sameObserver
	for _, run := range next.Runs {
		if run.Epoch > cp.Claim.Epoch {
			idleFinal = false // a later successful execution supersedes this final package
			break
		}
	}
	if cp.Archived && idleFinal && next.MaintenanceDevice() == cp.Claim.Runtime.DeviceID && next.IssuedClaims[cp.Claim.LeaseID] == cp.Claim {
		// A pending/failed attempt can replace CurrentRun before the previous
		// executor's final checkpoint arrives. Bind to that proven epoch, not
		// the most recent start intent. A new executor still fences this path.
		for _, r := range next.Runs {
			if r.Epoch == cp.Claim.Epoch && r.State == "stopped" && r.Evidence != nil && r.Runtime == cp.Claim.Runtime && r.CopyID == bound.ID && r.Evidence.FinalHistory == cp.CoversThrough && next.HistoryHead == cp.CoversThrough {
				cp.Archived = false
				break
			}
		}
	}
	if !cp.Archived {
		ok, err := prefixWith(headAt, next.ID, cp.CoversThrough)
		if err != nil {
			return Decision{}, true, err
		}
		if !ok {
			return Decision{}, true, ErrConflict
		}
	} else if next.IssuedClaims[cp.Claim.LeaseID] != cp.Claim {
		return Decision{}, true, ErrFenced
	}
	if cp.Recoverability == "verified" && cp.CoversThrough != next.HistoryHead {
		return Decision{}, true, ErrCheckpointLag
	}
	if !cp.Archived {
		next.CheckpointSync = nil
	}
	cp.SavedAt = now.UTC()
	next.Checkpoints[cp.ID] = cp
	if !cp.Archived && q.CheckpointRequestID != "" && next.CheckpointRequest != nil && next.CheckpointRequest.ID == q.CheckpointRequestID {
		next.CheckpointRequest = nil
	}
	linkStoppedCheckpoint(&next, bound, cp)
	refreshRestorable(&next)
	effects := []Effect{
		{Verify: &VerifyEffect{Copy: bound, Checkpoint: cp, Required: cp.Recoverability == "verified"}},
		{Pin: &PinEffect{State: state, Copy: bound, Checkpoint: cp}},
	}
	return Decision{State: next, Effects: effects, Result: Result{Archived: cp.Archived}}, true, nil
}

// DecideStop accepts stop evidence or an archived stale run. It only mutates
// the aggregate; the evidence facts are already complete on the request.
func DecideStop(state State, q Request) (Decision, bool, error) {
	if q.Action != "stop.evidence" && q.Action != "archive.stale" {
		return Decision{}, false, nil
	}
	p := q.Evidence
	if p == nil || len(p.ExitError) > 1024 || p.LegacyCursor != nil || !validID(p.ID) || p.RunID != q.RunID || !p.InputClosed || !sessions.ValidStopSupervisor(p.Supervisor) || p.ActiveProcesses == nil || *p.ActiveProcesses != 0 {
		return Decision{}, true, ErrConflict
	}
	r, ok := state.Runs[q.RunID]
	if !ok || r.Runtime != q.Runtime || r.CopyID != q.Copy.ID || p.EpochAtStop != r.Epoch || r.State == "not_started" {
		return Decision{}, true, ErrFenced
	}
	if r.Evidence != nil {
		return Decision{}, true, ErrConflict
	}
	if !p.FinalHistory.Valid() {
		return Decision{}, true, ErrConflict
	}
	// A connect-only Run never froze or uploaded a native package. Its evidence
	// names the Hub head at stop and marks the local tail unsynced; the marker is
	// the durable non-migratable note handoff and restore must honour.
	policy := NormalizeTransportPolicy(r.TransportPolicy)
	if r.TransportPolicy == "" {
		policy = NormalizeTransportPolicy(state.TransportPolicy)
	}
	if policy == TransportPolicyConnectOnly {
		if p.CheckpointID != "" {
			return Decision{}, true, ErrConflict
		}
		if !p.HistoryUnsynced {
			proof := *p
			proof.HistoryUnsynced = true
			p = &proof
		}
	}
	if p.CheckpointID != "" {
		cp, ok := state.Checkpoints[p.CheckpointID]
		if !ok || cp.Claim != q.Claim || cp.CoversThrough != p.FinalHistory {
			return Decision{}, true, ErrCheckpointLag
		}
	}
	active := state.Lease != nil && state.Lease.RunID == r.ID && owns(&state, q) == nil
	if state.Lease != nil && state.Lease.RunID == r.ID && !active {
		return Decision{}, true, ErrFenced
	}
	if q.Action == "archive.stale" && active {
		return Decision{}, true, ErrConflict
	}
	if active && p.FinalHistory != state.HistoryHead {
		return Decision{}, true, ErrConflict
	}
	next := cloneRunState(state)
	r = next.Runs[r.ID]
	r.State, r.Evidence = "stopped", p
	if p.ExitError != "" {
		r.Failure = &StartFailure{Reason: "process_exited", ProcessState: "created_exited_tree_zero", SessionAcquired: r.SessionAcquired, Message: p.ExitError}
	}
	next.Runs[r.ID] = r
	if active {
		// Keep the same upload claim for late final-checkpoint reports, but
		// atomically end managed execution and retain observation on this device.
		next.Lease.Mode, next.Lease.RunID = "observed", ""
		next.Lease.Base = next.HistoryHead
		next.MaintenanceDeviceID = r.Runtime.DeviceID
	}
	if next.Reservation != nil && next.Reservation.RunID == r.ID {
		next.Reservation = nil
	}
	return Decision{State: next, Result: Result{Archived: !active}}, true, nil
}

// DecideHistoryBatch accepts a canonical history batch. existing is the
// durable receipt for the same batch ID, when one exists.
func DecideHistoryBatch(state State, q Request, bound Copy, existing *Receipt, now time.Time) (Decision, bool, error) {
	if q.Action != "history.batch" {
		return Decision{}, false, nil
	}
	if err := owns(&state, q); err != nil {
		return Decision{}, true, err
	}
	if !validID(q.BatchID) || len(q.Lines) == 0 {
		return Decision{}, true, ErrConflict
	}
	batchHash := q
	batchHash.RequestID, batchHash.RequestHash = "", ""
	digest := HashRequest(batchHash)
	key := state.ID + ":" + q.Claim.LeaseID
	if existing != nil {
		if existing.Hash != digest {
			return Decision{}, true, ErrConflict
		}
		return Decision{State: state, Result: replayReceiptResult(*existing, state)}, true, nil
	}
	head, err := Advance(q.ExpectedHead, q.Lines)
	if err != nil || head != q.ResultingHead || q.ExpectedHead != state.HistoryHead {
		return Decision{}, true, ErrConflict
	}
	next := cloneRunState(state)
	next.HistoryHead = head
	next.UpdatedAt = now
	// Readiness is backed by accepted evidence, so advancing the canonical head
	// must re-derive it instead of inheriting the previous head's hint.
	ApplyRecoveryProofs(&next, next.recoveryProofs)
	return Decision{
		State: next,
		Effects: []Effect{
			{Append: &AppendEffect{LineageID: state.ID, Expected: q.ExpectedHead, Lines: q.Lines}},
			{PutReceipt: &ReceiptEffect{Key: key, Action: "history.batch", BatchID: q.BatchID, Receipt: Receipt{Hash: digest}}},
		},
	}, true, nil
}

// DecideObserve handles observer.register and reconcile. headAt reads one
// durable history head; every other fact comes from the aggregate.
func DecideObserve(state State, q Request, bound Copy, headAt func(int64) (Head, error), now time.Time) (Decision, bool, error) {
	if q.Action != "observer.register" && q.Action != "reconcile" {
		return Decision{}, false, nil
	}
	if got := state.DeviceCopies[q.Runtime.DeviceID]; got != "" && got != bound.ID {
		return Decision{}, true, ErrFenced
	}
	next := cloneRunState(state)
	result, err := reconcileAt(&next, headAt, q, now)
	if err != nil {
		return Decision{}, true, err
	}
	return Decision{State: next, Result: result}, true, nil
}

func prefixAt(headAt func(int64) (Head, error), id string, head Head) (bool, error) {
	return prefixWith(headAt, id, head)
}

func prefixWith(headAt func(int64) (Head, error), id string, head Head) (bool, error) {
	if !head.Valid() {
		return false, ErrConflict
	}
	h, err := headAt(head.Records)
	if errors.Is(err, ErrMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return h == head, nil
}

func reconcileAt(state *State, headAt func(int64) (Head, error), q Request, now time.Time) (Result, error) {
	base, err := prefixAt(headAt, state.ID, q.Base)
	if err != nil {
		return Result{}, err
	}
	if !base || !q.LocalHead.Valid() {
		return Result{}, ErrConflict
	}
	local, err := Advance(q.Base, q.Lines)
	if err != nil || local != q.LocalHead {
		return Result{}, ErrConflict
	}
	isPrefix, err := prefixAt(headAt, state.ID, local)
	if err != nil {
		return Result{}, err
	}
	result := Result{Content: "fork", Authority: "none"}
	if local == state.HistoryHead {
		result.Content = "synced"
	} else if isPrefix {
		result.Content = "stale"
	}
	if state.Lease != nil {
		if state.Lease.Runtime == q.Runtime && state.Lease.CopyID == q.Copy.ID {
			covers := q.Base.Records <= state.HistoryHead.Records && local.Records >= state.HistoryHead.Records
			if covers {
				n := state.HistoryHead.Records - q.Base.Records
				at, err := Advance(q.Base, q.Lines[:int(n)])
				if err != nil {
					return Result{}, err
				}
				if at == state.HistoryHead {
					result.Content, result.Authority = "synced", "claim"
				}
			}
		}
		return result, nil
	}
	if state.Reservation != nil {
		return result, nil
	}
	if q.Base == state.HistoryHead && local != q.Base {
		result.Content = "adopt"
	}
	if q.WantLease && state.CanObserve(q.Runtime.DeviceID) && (result.Content == "synced" || result.Content == "adopt") {
		grant(state, q, "observed", now)
		result.Authority = "claim"
	}
	return result, nil
}

// DecideRun handles run, observer, lease, start-failure and progress reports
// that only mutate the aggregate. bound is the copy already validated by the
// caller. Store reads and writes remain in the transaction.
func DecideRun(state State, q Request, bound Copy, now time.Time) (Decision, bool, error) {
	switch q.Action {
	case "run.stop":
		next := cloneRunState(state)
		r, ok := next.Runs[q.RunID]
		if !ok || r.Runtime != q.Runtime || r.CopyID != bound.ID {
			return Decision{}, true, ErrFenced
		}
		if r.State != "stopped" && r.State != "not_started" {
			r.State = "stopping"
			next.Runs[r.ID] = r
			next.InputHolder = ""
			next.InputVersion++
		}
		return Decision{State: next}, true, nil
	case "observer.heartbeat":
		next := cloneRunState(state)
		if err := owns(&next, q); err != nil {
			return Decision{}, true, err
		}
		next.Lease.ExpiresAt = now.Add(leaseDuration)
		return Decision{State: next}, true, nil
	case "observer.release":
		next := cloneRunState(state)
		if err := owns(&next, q); err != nil {
			return Decision{}, true, err
		}
		if next.Lease.Mode != "observed" || next.Reservation != nil {
			return Decision{}, true, ErrConflict
		}
		next.Lease = nil
		return Decision{State: next}, true, nil
	case "lease.upgrade", "lease.activate":
		next := cloneRunState(state)
		if _, err := activate(&next, q, now); err != nil {
			return Decision{}, true, err
		}
		return Decision{State: next}, true, nil
	case "start_failed":
		next := cloneRunState(state)
		if _, err := startFailed(&next, q); err != nil {
			return Decision{}, true, err
		}
		return Decision{State: next}, true, nil
	case "run.fail":
		next := cloneRunState(state)
		if _, err := runFail(&next, q, now); err != nil {
			return Decision{}, true, err
		}
		return Decision{State: next}, true, nil
	case "checkpoint.progress":
		next := cloneRunState(state)
		if owns(&next, q) != nil || (q.CheckpointRequestID != "" && (next.CheckpointRequest == nil || next.CheckpointRequest.ID != q.CheckpointRequestID)) {
			return Decision{}, true, ErrFenced
		}
		if (q.Stage != "LOCAL_CAPTURED" && q.Stage != "UPLOADING" && q.Stage != "FAILED") || len(q.Detail) > 1024 {
			return Decision{}, true, ErrConflict
		}
		next.CheckpointSync = &CheckpointRequest{ID: q.CheckpointID, DeviceID: q.Runtime.DeviceID, CreatedAt: now, Stage: q.Stage, Detail: q.Detail}
		if q.CheckpointRequestID != "" {
			next.CheckpointRequest.Stage, next.CheckpointRequest.Detail = q.Stage, q.Detail
		}
		return Decision{State: next}, true, nil
	}
	return Decision{}, false, nil
}

func cloneRunState(state State) State {
	next := state
	next.Runs = cloneRuns(state.Runs)
	next.Checkpoints = make(map[string]Checkpoint, len(state.Checkpoints))
	for k, v := range state.Checkpoints {
		next.Checkpoints[k] = v
	}
	if state.Lease != nil {
		lease := *state.Lease
		next.Lease = &lease
	}
	if state.Reservation != nil {
		reservation := *state.Reservation
		next.Reservation = &reservation
	}
	next.IssuedClaims = make(map[string]Claim, len(state.IssuedClaims))
	for k, v := range state.IssuedClaims {
		next.IssuedClaims[k] = v
	}
	if state.CheckpointSync != nil {
		sync := *state.CheckpointSync
		next.CheckpointSync = &sync
	}
	if state.CheckpointRequest != nil {
		request := *state.CheckpointRequest
		next.CheckpointRequest = &request
	}
	if state.SyncRequest != nil {
		request := *state.SyncRequest
		next.SyncRequest = &request
	}
	return next
}

// DecideSync handles sync.progress and sync.complete for on-demand session sync.
func DecideSync(state State, q Request, now time.Time) (Decision, bool, error) {
	if q.Action != "sync.progress" && q.Action != "sync.complete" {
		return Decision{}, false, nil
	}
	if q.SyncRequestID == "" || state.SyncRequest == nil || state.SyncRequest.ID != q.SyncRequestID {
		return Decision{}, true, ErrConflict
	}
	if state.SyncRequest.DeviceID != "" && q.Runtime.DeviceID != state.SyncRequest.DeviceID {
		return Decision{}, true, ErrFenced
	}
	next := cloneRunState(state)
	next.UpdatedAt = now
	if q.Action == "sync.complete" {
		next.SyncRequest = nil
		return Decision{State: next}, true, nil
	}
	if q.Stage != "SYNCING" && q.Stage != "FAILED" {
		return Decision{}, true, ErrConflict
	}
	if len(q.Detail) > 512 {
		return Decision{}, true, ErrConflict
	}
	next.SyncRequest.Stage = q.Stage
	next.SyncRequest.Detail = q.Detail
	return Decision{State: next}, true, nil
}

// InitInputs carries the reads an initialization decision needs.
type InitInputs struct {
	Caller        Caller
	AllowRecovery func(string) bool
	Now           time.Time
	Bound         Copy
	BoundOK       bool
	Listening     []Listening
	AutoListen    bool
}

// DecideInit handles init.reserve, init.heartbeat, init.bind_copy and
// init.stop. The caller supplies the bound copy and discovery rows for
// bind_copy; the decision returns the rows to persist.
func DecideInit(state State, q Request, in InitInputs) (Decision, bool, error) {
	if !strings.HasPrefix(q.Action, "init.") {
		return Decision{}, false, nil
	}
	next := state
	switch q.Action {
	case "init.reserve":
		if state.HistoryHead != EmptyHead() || state.Lease != nil || state.Reservation != nil || !validID(q.RunID) {
			return Decision{}, true, ErrConflict
		}
		for _, r := range state.Runs {
			if r.ID == q.RunID && r.State == "pending" {
				continue
			}
			if r.State == "stop_unknown" {
				if !in.AllowRecovery(state.RepoKey) {
					return Decision{}, true, ErrForbidden
				}
				if !in.Caller.Admin || !q.RecoveryConfirmed {
					return Decision{}, true, ErrRecoveryConfirmation
				}
				continue
			}
			if r.State != "stopped" && r.State != "not_started" && r.State != "failed" {
				return Decision{}, true, ErrConflict
			}
		}
		next.Runs = cloneRuns(state.Runs)
		run, ok := next.Runs[q.RunID]
		if ok {
			if run.State != "pending" || run.Runtime != q.Runtime || run.CopyID != "" || run.Epoch != 0 || run.Evidence != nil {
				return Decision{}, true, ErrConflict
			}
			run.State, run.SessionAcquired = "initializing", "unknown"
		} else {
			run = Run{ID: q.RunID, Runtime: q.Runtime, State: "initializing", SessionAcquired: "unknown"}
		}
		// Freeze the session policy into this Run. A later session-level change
		// must never turn this Run into a backup writer (or stop one early).
		run.TransportPolicy = NormalizeTransportPolicy(state.TransportPolicy)
		next.Reservation = &Reservation{ID: q.RunID, RunID: q.RunID, Runtime: q.Runtime, ExpectedHead: state.HistoryHead, ExpiresAt: in.Now.Add(reservationDuration)}
		next.Runs[q.RunID] = run
		next.CurrentRun = q.RunID
		next.UpdatedAt = in.Now
		return Decision{State: next}, true, nil
	}
	p := state.Reservation
	r, ok := state.Runs[q.RunID]
	if !ok || r.Runtime != q.Runtime || r.CopyID != "" || (q.Action != "init.stop" && (p == nil || p.RunID != r.ID || p.Runtime != q.Runtime)) {
		return Decision{}, true, ErrFenced
	}
	next.Runs = cloneRuns(state.Runs)
	if state.Reservation != nil {
		copied := *state.Reservation
		next.Reservation = &copied
	}
	switch q.Action {
	case "init.stop":
		e := q.Evidence
		if e == nil || len(e.ExitError) > 1024 || !validID(e.ID) || e.RunID != r.ID || e.EpochAtStop != 0 || !sessions.ValidStopSupervisor(e.Supervisor) || !e.InputClosed || e.ActiveProcesses == nil || *e.ActiveProcesses != 0 {
			return Decision{}, true, ErrConflict
		}
		r.State = "stopped"
		r.Evidence = e
		if e.ExitError != "" {
			r.Failure = &StartFailure{Reason: "process_exited", ProcessState: "created_exited_tree_zero", SessionAcquired: r.SessionAcquired, Message: e.ExitError}
		}
		next.Runs[r.ID] = r
		next.Reservation = nil
		return Decision{State: next}, true, nil
	}
	if r.State != "initializing" {
		return Decision{}, true, ErrConflict
	}
	next.Reservation.ExpiresAt = in.Now.Add(reservationDuration)
	if q.Action == "init.bind_copy" {
		if !in.BoundOK {
			return Decision{}, true, ErrFenced
		}
		c := in.Bound
		r.CopyID = c.ID
		r.State = "starting"
		next.Runs[r.ID] = r
		next.Reservation.CopyID = c.ID
		next.DeviceCopies = cloneStrings(state.DeviceCopies)
		if next.DeviceCopies == nil {
			next.DeviceCopies = map[string]string{}
		}
		next.DeviceCopies[c.DeviceID] = c.ID
		rows := make([]Listening, 0, len(in.Listening))
		for _, row := range in.Listening {
			if row.LineageID != state.ID && row.CopyID != c.ID {
				continue
			}
			matched := row.CopyID == c.ID || row.ID == c.ID
			row.Selected = in.AutoListen && matched
			if matched {
				row.LineageID, row.CopyID = state.ID, c.ID
			}
			rows = append(rows, row)
		}
		var effects []Effect
		if len(rows) > 0 {
			effects = append(effects, Effect{PutListening: rows})
		}
		return Decision{State: next, Effects: effects}, true, nil
	}
	next.Runs[r.ID] = r
	return Decision{State: next}, true, nil
}

// DecideLineageCreate validates the repository identity of a new lineage and
// stamps the requested transport policy. An invalid policy is refused rather
// than silently downgraded to sync: the operator asked for a privacy contract
// the Hub cannot honour.
func DecideLineageCreate(state State, q Request) (State, bool, error) {
	if q.Action != "lineage.create" {
		return State{}, false, nil
	}
	if state.RepoKey != q.RepoKey {
		return State{}, true, ErrConflict
	}
	policy := NormalizeTransportPolicy(q.TransportPolicy)
	if !ValidTransportPolicy(policy) {
		return State{}, true, ErrInvalid
	}
	// A lineage that predates the field has an empty policy, which reads as sync.
	// Persist a non-empty request plus the contract version; an empty request
	// keeps the legacy representation so old records round-trip unchanged.
	if q.TransportPolicy != "" && state.TransportPolicy == "" {
		state.TransportPolicy = policy
		state.TransportPolicyVersion = TransportPolicyVersion
	}
	return state, true, nil
}

// DecideCopyRegister validates one physical copy and returns the copy to
// persist. existingOK reports whether the store already has this copy ID.
func DecideCopyRegister(state State, q Request, existing Copy, existingOK bool) (Decision, bool, error) {
	if q.Action != "copy.register" {
		return Decision{}, false, nil
	}
	c := q.Copy
	if c.DeviceID != q.Runtime.DeviceID || c.LineageID != state.ID || !validID(c.ID) || !validID(c.HomeID) || !validID(c.FileInstanceID) || !validID(c.NativeKey) {
		return Decision{}, true, ErrConflict
	}
	if existingOK && existing != c && !(existing.HomeID == "" && existing.FileInstanceID == "" && existing.DeviceID == c.DeviceID && existing.NativeKey == c.NativeKey && existing.LineageID == c.LineageID) {
		return Decision{}, true, ErrConflict
	}
	return Decision{State: state, Effects: []Effect{{PutCopy: &CopyEffect{Copy: c}}}}, true, nil
}

func DecideCheckpoint(state State, q Request) (Decision, bool, error) {
	switch q.Action {
	case "checkpoint.audit":
		cp, ok := state.Checkpoints[q.CheckpointID]
		if !ok || cp.Workspace == nil || cp.Archived || (cp.Recoverability != "git_pending" && cp.Recoverability != "git_unavailable") {
			return Decision{}, true, ErrConflict
		}
		var effects []Effect
		switch q.Stage {
		case "verified":
			// The Git audit enables another restore attempt, without claiming native resume.
			cp.Recoverability = "partial"
			effects = append(effects, Effect{Audit: &AuditEffect{Checkpoint: cp}})
		case "git_unavailable":
			cp.Recoverability = q.Stage
		default:
			return Decision{}, true, ErrConflict
		}
		next := state
		next.Checkpoints = make(map[string]Checkpoint, len(state.Checkpoints))
		for k, v := range state.Checkpoints {
			next.Checkpoints[k] = v
		}
		next.Checkpoints[cp.ID] = cp
		refreshRestorable(&next)
		return Decision{State: next, Effects: effects}, true, nil
	case "checkpoint.discarded":
		cp, ok := state.Checkpoints[q.CheckpointID]
		if !ok || cp.Workspace == nil || cp.Recoverability != "deleting" || cp.Claim.Runtime.DeviceID != q.Runtime.DeviceID {
			return Decision{}, true, ErrConflict
		}
		next := state
		next.Checkpoints = make(map[string]Checkpoint, len(state.Checkpoints))
		for k, v := range state.Checkpoints {
			next.Checkpoints[k] = v
		}
		delete(next.Checkpoints, cp.ID)
		refreshRestorable(&next)
		return Decision{
			State:   next,
			Effects: []Effect{{Unpin: &UnpinEffect{State: state, Checkpoint: cp}}},
		}, true, nil
	}
	return Decision{}, false, nil
}

func cloneRuns(runs map[string]Run) map[string]Run {
	out := make(map[string]Run, len(runs))
	for k, v := range runs {
		out[k] = v
	}
	return out
}

func cloneStrings(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneRun(state State, id string) (State, Run, bool) {
	run, ok := state.Runs[id]
	if !ok {
		return state, Run{}, false
	}
	runs := make(map[string]Run, len(state.Runs))
	for k, v := range state.Runs {
		runs[k] = v
	}
	state.Runs = runs
	return state, run, true
}
