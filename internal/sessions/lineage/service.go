package lineage

import (
	"agentrepo/internal/sessions"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"time"
)

type Service struct {
	store         Store
	now           func() time.Time
	verify        CheckpointVerifier
	allowRecovery func(string) bool
	// remoteControl reports whether a remote-only controller is attached to a
	// lineage right now. It is a transient live fact, not stored policy.
	remoteControl func(lineageID string) bool
	// capabilities is the complete Snapshot list: the built-in live behavior
	// first, then the validated extras this process actually implements.
	capabilities []string
}

type Options struct {
	Now              func() time.Time
	VerifyCheckpoint CheckpointVerifier
	// A deployment can prohibit unproven recovery for selected repositories.
	AllowRecovery func(repoKey string) bool
	// RemoteControl reports that a remote-only controller is currently attached to
	// this lineage. While it returns true, content uploads are refused with
	// ErrRemoteControl so the session is not backed up from a phone. The answer
	// must be cheap and side-effect free: it is consulted on every content write.
	// Nil means the deployment does not track controllers, so nothing is paused.
	RemoteControl func(lineageID string) bool
	// ExtraCapabilities names optional behavior implemented by the composition
	// root, such as a native-state engine that can read a v2 attachment closure.
	// Names are opaque here: core validates only their portable plain-ID shape,
	// never a fixed catalogue, so it does not import app or transport packages.
	// Empty keeps the historical two-capability Snapshot exactly.
	ExtraCapabilities []string
}

func New(store Store, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.AllowRecovery == nil {
		opts.AllowRecovery = func(string) bool { return true }
	}
	capabilities := []string{CapabilityLivePrefixFence, CapabilityLiveQuotaStatus, CapabilityConnectOnly}
	for _, capability := range normalizeExtraCapabilities(opts.ExtraCapabilities) {
		if capability == CapabilityLivePrefixFence || capability == CapabilityLiveQuotaStatus || capability == CapabilityConnectOnly {
			continue
		}
		capabilities = append(capabilities, capability)
	}
	return &Service{store: store, now: opts.Now, verify: opts.VerifyCheckpoint, allowRecovery: opts.AllowRecovery, remoteControl: opts.RemoteControl, capabilities: capabilities}
}

const (
	// maxCapabilityNameBytes bounds one advertised capability, and
	// maxExtraCapabilities bounds how many a composition root may add.
	maxCapabilityNameBytes = 96
	maxExtraCapabilities   = 32
)

// normalizeExtraCapabilities copies and deduplicates the extras, keeping the
// first occurrence of each valid plain ID. Invalid values are omitted from the
// wire rather than echoed: a source path or an arbitrary diagnostic string must
// never become an advertised capability.
func normalizeExtraCapabilities(extra []string) []string {
	if len(extra) == 0 {
		return nil
	}
	out := make([]string, 0, len(extra))
	seen := map[string]bool{}
	for _, capability := range extra {
		if len(out) == maxExtraCapabilities {
			break
		}
		if !validCapabilityName(capability) || seen[capability] {
			continue
		}
		seen[capability] = true
		out = append(out, capability)
	}
	return out
}

// validCapabilityName accepts the portable plain-ID shape used by every
// existing capability: lowercase ASCII letters, digits, '-', '.', '_' and '/',
// bounded in length, alphanumeric at both ends, and without a parent path
// segment. Unknown but well-formed names are valid because the name is an
// opt-in contract, not a core catalogue.
func validCapabilityName(name string) bool {
	if len(name) == 0 || len(name) > maxCapabilityNameBytes {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '/':
		default:
			return false
		}
	}
	first, last := name[0], name[len(name)-1]
	if !capabilityAlnum(first) || !capabilityAlnum(last) || strings.Contains(name, "..") {
		return false
	}
	return true
}

func capabilityAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

const leaseDuration = 60 * time.Second
const reservationDuration = 60 * time.Second

// checkpointRequestDuration bounds how long an unanswered manual save stays
// visible. Runners scan every few seconds, so this is many retries, and a
// request left behind by an offline device must not block a later request.
const checkpointRequestDuration = 2 * time.Minute

func (s *Service) Snapshot(ctx context.Context, caller Caller) (Snapshot, error) {
	capabilities := append([]string(nil), s.capabilities...)
	if len(capabilities) == 0 {
		// A Service constructed by a test without New still advertises the
		// historical behavior instead of silently dropping it.
		capabilities = []string{CapabilityLivePrefixFence, CapabilityLiveQuotaStatus}
	}
	out := Snapshot{States: []State{}, Copies: []Copy{}, Replacements: []RuntimeReplacement{}, Capabilities: capabilities}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		if caller.Principal == "" {
			return ErrForbidden
		}
		if _, err := migrateWorkspaceCatalog(tx, s.now().UTC()); err != nil {
			return err
		}
		if caller.DeviceID != "" {
			r, err := tx.Runtime(caller.DeviceID)
			if err != nil && !errors.Is(err, ErrMissing) {
				return err
			}
			out.Runtime = r
		}
		states, err := tx.States()
		if err != nil {
			return err
		}
		if caller.Admin || caller.DeviceID != "" {
			replacements, err := tx.Replacements(caller.DeviceID, s.now().UTC())
			if err != nil {
				return err
			}
			for _, replacement := range replacements {
				current, err := tx.Runtime(replacement.OldRuntime.DeviceID)
				if err != nil {
					return err
				}
				if replacement.UsedAt == nil && current != replacement.OldRuntime {
					continue
				}
				impacts := replacementImpacts(states, replacement.OldRuntime)
				if replacement.UsedAt == nil && !reflect.DeepEqual(replacement.Affected, impacts) {
					continue
				}
				if replacementVisible(caller, replacement, replacement.Affected) && replacementVisible(caller, replacement, impacts) {
					out.Replacements = append(out.Replacements, replacement)
				}
			}
		}
		visible := map[string]bool{}
		for _, state := range states {
			if allowed(caller, state.RepoKey) {
				if err := Expire(tx, &state, s.now().UTC()); err != nil {
					return err
				}
				out.States = append(out.States, state)
				visible[state.ID] = true
				if err := tx.PutState(state); err != nil {
					return err
				}
			}
		}
		copies, err := tx.Copies()
		if err != nil {
			return err
		}
		for _, c := range copies {
			if visible[c.LineageID] {
				out.Copies = append(out.Copies, c)
			}
		}
		return nil
	})
	return out, err
}

func (s *Service) History(ctx context.Context, caller Caller, id string, after int64, limit int) (HistoryPage, error) {
	if after < 0 || limit < 1 || limit > 256 {
		return HistoryPage{}, ErrConflict
	}
	var page HistoryPage
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if !allowed(caller, state.RepoKey) {
			return ErrForbidden
		}
		page.Head = state.HistoryHead
		page.From, err = tx.HeadAt(id, after)
		if err != nil {
			return err
		}
		page.Lines, err = tx.History(id, after, limit)
		if err != nil {
			return err
		}
		page.Through, err = Advance(page.From, page.Lines)
		return err
	})
	return page, err
}

func validID(s string) bool { return s != "" && len(s) <= 256 && !strings.ContainsAny(s, "\x00\r\n") }
func newID() string         { var b [16]byte; _, _ = rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func allowed(c Caller, repo string) bool {
	if c.Principal == "" {
		return false
	}
	if c.Admin {
		return true
	}
	for _, grant := range c.Repos {
		if grant == "*" || grant == repo {
			return true
		}
	}
	return false
}
func runtimeEqual(a, b Runtime) bool { return a == b && a.Generation > 0 }
func currentRuntime(tx Transaction, r Runtime) error {
	stored, err := tx.Runtime(r.DeviceID)
	if errors.Is(err, ErrMissing) || (err == nil && !runtimeEqual(stored, r)) {
		return ErrFenced
	}
	return err
}

// RequireWorkspaceVerification invalidates source-side Git attestations after a database restore.
func (s *Service) RequireWorkspaceVerification(ctx context.Context, missing map[string]bool) error {
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		states, err := tx.States()
		if err != nil {
			return err
		}
		for _, state := range states {
			changed := false
			for id, r := range state.Runs {
				if r.Worktree != nil && (r.Worktree.Status == "cleanup_requested" || r.Worktree.Status == "discard_requested") {
					r.Worktree.Status = "blocked"
					state.Runs[id] = r
					changed = true
				}
			}
			for id, cp := range state.Checkpoints {
				if !cp.Archived && (cp.Recoverability == "partial" || cp.Recoverability == "verified" || cp.Recoverability == "git_pending" || cp.Recoverability == "git_unavailable" || cp.Recoverability == "cas_unavailable" || cp.Recoverability == "deleting") {
					incomplete := missing[cp.Manifest]
					if cp.Code != nil {
						incomplete = incomplete || missing[cp.Code.ManifestSHA256] || missing[cp.Code.BundleSHA256]
					}
					for _, digest := range cp.Objects {
						incomplete = incomplete || missing[digest]
					}
					if incomplete {
						cp.Recoverability = "cas_unavailable"
					} else if cp.Workspace != nil {
						cp.Recoverability = "git_pending"
					} else {
						continue
					}
					state.Checkpoints[id] = cp
					changed = true
				}
			}
			if changed {
				refreshRestorable(&state)
				if err := tx.PutState(state); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
func (s *Service) Get(ctx context.Context, caller Caller, id string) (State, error) {
	var state State
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		var err error
		state, err = tx.State(id)
		if err != nil {
			return err
		}
		if !allowed(caller, state.RepoKey) {
			return ErrForbidden
		}
		if err = Expire(tx, &state, s.now().UTC()); err != nil {
			return err
		}
		return tx.PutState(state)
	})
	return state, err
}

// Apply serializes runtime fencing, repository scope, content CAS and the
// idempotency receipt with the write. Errors never leave partial transitions.
func (s *Service) Apply(ctx context.Context, caller Caller, q Request) (Result, error) {
	if q.Version != Version {
		return Result{}, ErrUnsupported
	}
	// history.live.publish is an alias. Both spellings share one receipt key.
	if q.Action == "history.live.publish" {
		q.Action = "live.publish"
	}
	if caller.Principal == "" || !validID(q.RequestID) || !validID(q.Action) {
		return Result{}, ErrForbidden
	}
	if q.Action == "live.status.report" {
		return s.reportLiveStatus(ctx, caller, q)
	}
	if q.Action == "runtime.register" && q.Replace {
		return Result{}, ErrForbidden
	}
	if q.Action == "runtime.replacement.request" || q.Action == "runtime.replacement.confirm" {
		return s.replacementAction(ctx, caller, q)
	}
	// A session policy change is an operator decision, not a device action: the
	// authenticated administrator may change it without presenting a runtime.
	if caller.DeviceID == "" && q.Action != "runtime.register" && q.Action != "start.reserve" && q.Action != "lineage.create" && q.Action != "fork.create" && q.Action != "run.stop" && q.Action != "session.policy" {
		return Result{}, ErrForbidden
	}
	hash := HashRequest(q)
	if q.RequestHash != "" && q.RequestHash != hash {
		return Result{}, ErrConflict
	}
	var result Result
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		now := s.now().UTC() // sample AFTER entering the serialized transaction
		if q.Action != "runtime.register" {
			// Live publishing is authored by the device itself. Administrators may
			// manage other protocol actions, but never publish on another device's behalf.
			if caller.DeviceID != q.Runtime.DeviceID && (!caller.Admin || q.Action == "live.publish") {
				return ErrForbidden
			}
			// Old runtimes may archive evidence for their own Run; they cannot
			// mutate any current authority. All other actions require generation.
			// A session policy change names no runtime, so it is exempt.
			if q.Action != "archive.stale" && q.Action != "session.policy" {
				if err := currentRuntime(tx, q.Runtime); err != nil {
					return err
				}
			}
		}
		var state State
		if q.Action != "runtime.register" && q.Action != "runtime.release" {
			if !validID(q.LineageID) {
				return ErrConflict
			}
			var err error
			state, err = tx.State(q.LineageID)
			if errors.Is(err, ErrMissing) && q.Action == "lineage.create" {
				if !validID(q.RepoKey) || (!strings.HasPrefix(q.RepoKey, "git:") && !strings.HasPrefix(q.RepoKey, "local:")) {
					return ErrConflict
				}
				// A new lineage may start connect-only, which is how an operator
				// keeps a remote-control-only session from ever uploading content.
				// An unknown policy is refused rather than silently downgraded.
				policy := NormalizeTransportPolicy(q.TransportPolicy)
				if !ValidTransportPolicy(policy) {
					return ErrConflict
				}
				state = State{ID: q.LineageID, RepoKey: q.RepoKey, HistoryHead: EmptyHead(), Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{}}
				if policy != TransportPolicySync {
					stamp := now.UTC()
					state.TransportPolicy = policy
					state.TransportPolicyVersion = TransportPolicyVersion
					state.TransportPolicyUpdatedAt = &stamp
				}
			} else if err != nil {
				return err
			}
			if state.DiscardedBranch() {
				return ErrFenced
			}
			if !allowed(caller, state.RepoKey) {
				return ErrForbidden
			}
			if err := Expire(tx, &state, now); err != nil {
				return err
			}
			if q.Action == "history.batch" || q.Action == "observer.heartbeat" || q.Action == "live.publish" {
				if err := owns(&state, q); err != nil {
					return err
				}
			}
		}
		// Authorization is deliberately checked again on a retry. A durable
		// receipt is not a capability after a grant or runtime is revoked.
		old, err := tx.Receipt(caller.Principal, q.Action, q.RequestID)
		if err == nil {
			if old.Hash != hash {
				return ErrConflict
			}
			if q.Action == "runtime.register" {
				if old.Result.Runtime == nil {
					return ErrConflict
				}
				if err := currentRuntime(tx, *old.Result.Runtime); err != nil {
					return err
				}
			}
			result = old.Result
			return refreshResultRecovery(tx, &result)
		}
		if !errors.Is(err, ErrMissing) {
			return err
		}
		if q.Action == "runtime.register" {
			result, err = registerRuntime(tx, caller, q)
		} else if q.Action == "runtime.release" {
			states, e := tx.States()
			if e != nil {
				return e
			}
			// Releasing a runtime does not claim that its processes stopped.
			// A stop_unknown Run already carries no authority; keeping it
			// unknown must not block the device from registering a new runtime,
			// or one ambiguous Run would fence every session on that Runner.
			// Live Runs still block release, and the unknown lineage continues
			// to require explicit recovery before it can start again.
			for _, state := range states {
				for _, run := range state.Runs {
					if run.Runtime == q.Runtime && (run.State == "initializing" || run.State == "running" || run.State == "starting" || run.State == "stopping") {
						return ErrConflict
					}
				}
			}
			r := q.Runtime
			r.ID = ""
			result = Result{Runtime: &r}
			err = tx.PutRuntime(r)
		} else {
			if err = Expire(tx, &state, now); err != nil {
				return err
			}
			result, err = s.transition(ctx, tx, caller, &state, q, now)
			if err == nil {
				err = tx.PutState(state)
			}
			if result.State == nil {
				result.State = &state
			}
		}
		if err != nil {
			return err
		}
		if err := refreshResultRecovery(tx, &result); err != nil {
			return err
		}
		return tx.PutReceipt(caller.Principal, q.Action, q.RequestID, Receipt{Hash: hash, Result: result})
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

// Receipts preserve the accepted operation's snapshot, event and authorization
// data. Recovery hints are live metadata: resolve them from this transaction's
// trusted state instead of replaying serialized proof claims. A checkpoint may
// retain its historical proof while no longer covering the current history head.
func refreshResultRecovery(tx Transaction, result *Result) error {
	if result.State == nil {
		return nil
	}
	current, err := tx.State(result.State.ID)
	if err != nil {
		return err
	}
	snapshot := *result.State
	ApplyRecoveryProofs(&snapshot, current.recoveryProofs)
	if snapshot.Recoverable && snapshot.Checkpoints[snapshot.RecoverableCheckpoint].CoversThrough != current.HistoryHead {
		snapshot.Recoverable, snapshot.RecoverableCheckpoint = false, ""
	}
	// An attempt hint must describe the current authoritative head and an
	// unchanged, still available checkpoint. The historical snapshot itself is
	// retained for ACK replay, including any old checkpoint descriptors.
	snapshot.Restorable, snapshot.RestorableCheckpoint = false, ""
	var attempts []string
	if snapshot.HistoryHead == current.HistoryHead {
		for id, cp := range snapshot.Checkpoints {
			live, ok := current.Checkpoints[id]
			if ok && CanAttemptRestore(cp) && CanAttemptRestore(live) && live.CoversThrough == current.HistoryHead && SameCheckpointContent(cp, live) {
				attempts = append(attempts, id)
			}
		}
	}
	snapshot.RestorableCheckpoint = preferredCheckpoint(&current, attempts)
	snapshot.Restorable = snapshot.RestorableCheckpoint != ""
	result.State = &snapshot
	return nil
}

func registerRuntime(tx Transaction, caller Caller, q Request) (Result, error) {
	r := q.Runtime
	if !validID(r.DeviceID) || !validID(r.ID) || !validID(r.MachineID) {
		return Result{}, ErrConflict
	}
	if caller.DeviceID != r.DeviceID && !caller.Admin {
		return Result{}, ErrForbidden
	}
	old, err := tx.Runtime(r.DeviceID)
	if err == nil {
		if old.ID == r.ID && old.MachineID == r.MachineID {
			if r.Generation != 0 && r.Generation != old.Generation {
				return Result{}, ErrFenced
			}
			return Result{Runtime: &old}, nil
		}
		if old.ID != "" && (!caller.Admin || !q.Replace) {
			return Result{}, ErrForbidden
		}
		if r.Generation != old.Generation {
			return Result{}, ErrFenced
		}
		r.Generation++
	} else if errors.Is(err, ErrMissing) {
		if r.Generation != 0 || q.Replace {
			return Result{}, ErrConflict
		}
		r.Generation = 1
	} else {
		return Result{}, err
	}
	if err = tx.PutRuntime(r); err != nil {
		return Result{}, err
	}
	return Result{Runtime: &r}, nil
}

// Expire applies clock/runtime fences without claiming that a process stopped.
func Expire(tx Transaction, state *State, now time.Time) error {
	for id, run := range state.Runs {
		if run.State != "pending" || run.Runtime.Generation == 0 {
			continue
		}
		err := currentRuntime(tx, run.Runtime)
		if err != nil && !errors.Is(err, ErrFenced) {
			return err
		}
		if err != nil {
			run.State, run.SessionAcquired = "not_started", "never"
			run.Failure = &StartFailure{Reason: "process_exited", ProcessState: "not_created", SessionAcquired: "never"}
			state.Runs[id] = run
		}
	}
	if state.Lease != nil {
		l := state.Lease
		err := currentRuntime(tx, l.Runtime)
		if err != nil && !errors.Is(err, ErrFenced) {
			return err
		}
		if !now.Before(l.ExpiresAt) || err != nil {
			if r, ok := state.Runs[l.RunID]; ok && r.State != "stopped" {
				r.State = "stop_unknown"
				state.Runs[r.ID] = r
			}
			state.Lease = nil
		}
	}
	if p := state.Reservation; p != nil {
		err := currentRuntime(tx, p.Runtime)
		if err != nil && !errors.Is(err, ErrFenced) {
			return err
		}
		if !now.Before(p.ExpiresAt) || err != nil {
			r := state.Runs[p.RunID]
			if r.State == "starting" || r.State == "initializing" {
				r.State = "stop_unknown"
				state.Runs[r.ID] = r
			}
			state.Reservation = nil
		}
	}
	if r := state.CheckpointRequest; r != nil && !now.Before(r.CreatedAt.Add(checkpointRequestDuration)) {
		state.CheckpointRequest = nil
	}
	return nil
}

func owns(state *State, q Request) error {
	if state.Lease == nil || state.Lease.Claim != q.Claim || q.Claim.Runtime != q.Runtime || q.Copy.ID != q.Claim.CopyID {
		return ErrFenced
	}
	return nil
}

func boundCopy(tx Transaction, state *State, q Request) (Copy, error) {
	c, err := tx.Copy(q.Copy.ID)
	if err != nil {
		return c, err
	}
	if c.LineageID != state.ID || c.DeviceID != q.Runtime.DeviceID {
		// A fork retires the old upload binding, but not its managed process
		// history. Late proof must still be attachable to that original Run.
		if c.LineageID == "" && c.DeviceID == q.Runtime.DeviceID && (q.Action == "archive.stale" || q.Action == "stop.evidence") {
			r, ok := state.Runs[q.RunID]
			if ok && r.CopyID == c.ID && r.Runtime == q.Runtime {
				return c, nil
			}
		}
		return c, ErrFenced
	}
	return c, nil
}

func prefix(tx Transaction, id string, head Head) (bool, error) {
	if !head.Valid() {
		return false, ErrConflict
	}
	h, err := tx.HeadAt(id, head.Records)
	if errors.Is(err, ErrMissing) {
		return false, nil
	}
	return h == head, err
}

func grant(state *State, q Request, mode string, now time.Time) {
	state.Epoch++
	state.Lease = &Lease{Claim: Claim{LeaseID: newID(), Epoch: state.Epoch, Runtime: q.Runtime, CopyID: q.Copy.ID}, Mode: mode, Base: state.HistoryHead, ExpiresAt: now.Add(leaseDuration)}
	state.IssuedClaims[state.Lease.LeaseID] = state.Lease.Claim
}

func (s *Service) transition(ctx context.Context, tx Transaction, caller Caller, state *State, q Request, now time.Time) (Result, error) {
	if state.HiddenBranch() && (q.Action == "start.reserve" || q.Action == "init.reserve") {
		return Result{}, ErrConflict
	}
	switch q.Action {
	case "workspace.aborted":
		run, ok := state.Runs[q.RunID]
		if !ok || run.Runtime.DeviceID != q.Runtime.DeviceID || run.AbortIntegration != "pending" || (q.Stage != "done" && q.Stage != "failed") {
			return Result{}, ErrConflict
		}
		run.AbortIntegration = q.Stage
		run.AbortMessage = q.Detail
		state.Runs[q.RunID] = run
		return Result{}, nil
	case "workspace.bind":
		run, ok := state.Runs[q.RunID]
		if !ok || run.State != "pending" || run.Runtime != q.Runtime || run.Origin != "hub" || q.WorkspacePath == "" || len(q.WorkspacePath) > 4096 || strings.ContainsAny(q.WorkspacePath, "\x00\r\n") {
			return Result{}, ErrConflict
		}
		if state.DeviceWorkspaces == nil {
			state.DeviceWorkspaces = map[string]string{}
		}
		state.DeviceWorkspaces[q.Runtime.DeviceID] = q.WorkspacePath
		c, err := tx.WorkspaceCatalog()
		if err != nil {
			return Result{}, err
		}
		if p, ok := c.Projects[state.ProjectID]; ok {
			w := registerWorkspace(&c, p, q.Runtime.DeviceID, q.WorkspacePath, now)
			if w.ProjectID != p.ID {
				return Result{}, ErrConflict
			}
			run.WorkspaceID = w.ID
			state.Runs[q.RunID] = run
			if state.WorkspaceBindings == nil {
				state.WorkspaceBindings = map[string]string{}
			}
			if run.WorkspaceMode == "default" || (run.WorkspaceMode == "bound" && !run.CreateWorkspace && run.RequestedWorkspacePath == "" && state.WorkspaceBindings[q.Runtime.DeviceID] == "") {
				state.WorkspaceBindings[q.Runtime.DeviceID] = ""
			} else {
				state.WorkspaceBindings[q.Runtime.DeviceID] = w.ID
			}
			if err = tx.PutWorkspaceCatalog(c); err != nil {
				return Result{}, err
			}
		}
		return Result{}, nil
	case "workspace.integration":
		run, ok := state.Runs[q.RunID]
		if !ok || run.Runtime != q.Runtime || run.State != "pending" || q.Integration == nil {
			return Result{}, ErrConflict
		}
		if len(q.Integration.Message) > 8192 || len(q.Integration.Conflicts) > 10000 {
			return Result{}, ErrConflict
		}
		run.Integration = q.Integration
		state.Runs[q.RunID] = run
		return Result{}, nil
	case "worktree.report":
		run, ok := state.Runs[q.RunID]
		w := q.Worktree
		if !ok || run.Runtime.DeviceID != q.Runtime.DeviceID || w == nil || len(w.RepositoryPath) > 4096 || len(w.Path) > 4096 || w.Path == "" {
			return Result{}, ErrConflict
		}
		if run.Worktree == nil {
			if run.State != "pending" || w.Status != "restored" || state.Checkpoints[w.CheckpointID].Workspace == nil {
				return Result{}, ErrConflict
			}
		} else {
			if run.Worktree.Bound != w.Bound || run.Worktree.RepositoryPath != w.RepositoryPath || run.Worktree.Path != w.Path || run.Worktree.CheckpointID != w.CheckpointID {
				return Result{}, ErrConflict
			}
			switch w.Status {
			case "restored":
				if run.State != "pending" {
					return Result{}, ErrConflict
				}
			case "clean", "modified", "blocked", "removed":
			default:
				return Result{}, ErrConflict
			}
			pendingCleanup := run.Worktree.Status == "cleanup_requested" || run.Worktree.Status == "discard_requested"
			if run.Worktree.Status == "removed" || (w.Status == "removed" && !pendingCleanup) || (pendingCleanup && w.Status != "blocked" && w.Status != "removed") {
				return Result{}, ErrConflict
			}
		}
		run.Worktree = w
		state.Runs[q.RunID] = run
		return Result{}, nil
	case "checkpoint.discarded":
		cp, ok := state.Checkpoints[q.CheckpointID]
		if !ok || cp.Workspace == nil || cp.Recoverability != "deleting" || cp.Claim.Runtime.DeviceID != q.Runtime.DeviceID {
			return Result{}, ErrConflict
		}
		if err := tx.UnpinWorkspace(*state, cp); err != nil {
			return Result{}, err
		}
		delete(state.Checkpoints, cp.ID)
		refreshRestorable(state)
		return Result{}, nil
	case "checkpoint.audit":
		cp, ok := state.Checkpoints[q.CheckpointID]
		if !ok || cp.Workspace == nil || cp.Archived || (cp.Recoverability != "git_pending" && cp.Recoverability != "git_unavailable") {
			return Result{}, ErrConflict
		}
		switch q.Stage {
		case "verified":
			// The Git audit enables another restore attempt, without claiming native resume.
			cp.Recoverability = "partial"
			c, err := tx.Copy(cp.Claim.CopyID)
			if err != nil {
				return Result{}, err
			}
			if s.verify == nil {
				return Result{}, ErrUnsupported
			}
			if err = s.verify(ctx, c, cp); err != nil {
				return Result{}, err
			}
		case "git_unavailable":
			cp.Recoverability = q.Stage
		default:
			return Result{}, ErrConflict
		}
		state.Checkpoints[cp.ID] = cp
		refreshRestorable(state)
		return Result{}, nil
	case "lineage.create":
		if state.RepoKey != q.RepoKey {
			return Result{}, ErrConflict
		}
		return Result{}, nil
	case "copy.register":
		c := q.Copy
		if c.DeviceID != q.Runtime.DeviceID || c.LineageID != state.ID || !validID(c.ID) || !validID(c.HomeID) || !validID(c.FileInstanceID) || !validID(c.NativeKey) {
			return Result{}, ErrConflict
		}
		old, err := tx.Copy(c.ID)
		if err == nil && old != c && !(old.HomeID == "" && old.FileInstanceID == "" && old.DeviceID == c.DeviceID && old.NativeKey == c.NativeKey && old.LineageID == c.LineageID) {
			return Result{}, ErrConflict
		}
		if err != nil && !errors.Is(err, ErrMissing) {
			return Result{}, err
		}
		return Result{Copy: &c}, tx.PutCopy(c)
	}

	if q.Action == "init.reserve" {
		if state.HistoryHead != EmptyHead() || state.Lease != nil || state.Reservation != nil || !validID(q.RunID) {
			return Result{}, ErrConflict
		}
		for _, r := range state.Runs {
			if r.ID == q.RunID && r.State == "pending" {
				continue
			}
			if r.State == "stop_unknown" {
				if !s.allowRecovery(state.RepoKey) {
					return Result{}, ErrForbidden
				}
				if !caller.Admin || !q.RecoveryConfirmed {
					return Result{}, ErrRecoveryConfirmation
				}
				continue
			}
			if r.State != "stopped" && r.State != "not_started" && r.State != "failed" {
				return Result{}, ErrConflict
			}
		}
		run, ok := state.Runs[q.RunID]
		if ok {
			// An administrator start intent becomes the initialization Run; it is
			// not a second request record.
			if run.State != "pending" || run.Runtime != q.Runtime || run.CopyID != "" || run.Epoch != 0 || run.Evidence != nil {
				return Result{}, ErrConflict
			}
			run.State, run.SessionAcquired = "initializing", "unknown"
		} else {
			run = Run{ID: q.RunID, Runtime: q.Runtime, State: "initializing", SessionAcquired: "unknown"}
		}
		state.Reservation = &Reservation{ID: q.RunID, RunID: q.RunID, Runtime: q.Runtime, ExpectedHead: state.HistoryHead, ExpiresAt: now.Add(reservationDuration)}
		state.Runs[q.RunID] = run
		state.CurrentRun = q.RunID
		state.UpdatedAt = now
		return Result{}, nil
	}
	if q.Action == "init.heartbeat" || q.Action == "init.bind_copy" || q.Action == "init.stop" {
		p := state.Reservation
		r, ok := state.Runs[q.RunID]
		if !ok || r.Runtime != q.Runtime || r.CopyID != "" || (q.Action != "init.stop" && (p == nil || p.RunID != r.ID || p.Runtime != q.Runtime)) {
			return Result{}, ErrFenced
		}
		if q.Action == "init.stop" {
			e := q.Evidence
			if e == nil || len(e.ExitError) > 1024 || !validID(e.ID) || e.RunID != r.ID || e.EpochAtStop != 0 || !sessions.ValidStopSupervisor(e.Supervisor) || !e.InputClosed || e.ActiveProcesses == nil || *e.ActiveProcesses != 0 {
				return Result{}, ErrConflict
			}
			r.State = "stopped"
			r.Evidence = e
			if e.ExitError != "" {
				r.Failure = &StartFailure{Reason: "process_exited", ProcessState: "created_exited_tree_zero", SessionAcquired: r.SessionAcquired, Message: e.ExitError}
			}
			state.Runs[r.ID] = r
			state.Reservation = nil
			return Result{}, nil
		}
		if r.State != "initializing" {
			return Result{}, ErrConflict
		}
		p.ExpiresAt = now.Add(reservationDuration)
		if q.Action == "init.bind_copy" {
			c, err := boundCopy(tx, state, q)
			if err != nil {
				return Result{}, err
			}
			r.CopyID = c.ID
			r.State = "starting"
			state.Runs[r.ID] = r
			p.CopyID = c.ID
			if err := bindDeviceCopy(tx, state, c); err != nil {
				return Result{}, err
			}
		}
		return Result{}, nil
	}
	if q.Action == "run.fail" {
		return runFail(state, q, now)
	}
	if q.Action == "session.policy" {
		return setTransportPolicy(state, caller, q, now)
	}
	c, err := boundCopy(tx, state, q)
	if err != nil {
		return Result{}, err
	}
	// A connect-only lineage accepts control actions only. Content uploads are
	// refused here as well as in the Runner, so a stale outbox, an old client or a
	// forged request cannot turn remote control into a silent backup.
	if state.ConnectOnly() && connectOnlyContentAction(q.Action) {
		return Result{}, ErrTransportPolicy
	}
	// A remote-only controller (typically a phone) pauses backups for as long as
	// it stays attached. The decision belongs to the controller, so it is a live
	// fact rather than stored session policy: the computer side resumes uploads
	// as soon as the phone disconnects.
	if connectOnlyContentAction(q.Action) && s.remoteControlPaused(state.ID) {
		return Result{}, ErrRemoteControl
	}
	switch q.Action {
	case "run.stop":
		r, ok := state.Runs[q.RunID]
		if !ok || r.Runtime != q.Runtime || r.CopyID != c.ID {
			return Result{}, ErrFenced
		}
		if r.State != "stopped" && r.State != "not_started" {
			r.State = "stopping"
			state.Runs[r.ID] = r
			state.InputHolder = ""
			state.InputVersion++
		}
	case "observer.register", "reconcile":
		if bound := state.DeviceCopies[q.Runtime.DeviceID]; bound != "" && bound != c.ID {
			return Result{}, ErrFenced
		}
		// Registration and heartbeat stay available to connect-only sessions. Only
		// the record bodies are refused.
		if state.ConnectOnly() && len(q.Lines) > 0 {
			return Result{}, ErrTransportPolicy
		}
		return reconcile(tx, state, q, now)
	case "observer.heartbeat":
		if err := owns(state, q); err != nil {
			return Result{}, err
		}
		state.Lease.ExpiresAt = now.Add(leaseDuration)
	case "observer.release":
		if err := owns(state, q); err != nil {
			return Result{}, err
		}
		if state.Lease.Mode != "observed" || state.Reservation != nil {
			return Result{}, ErrConflict
		}
		state.Lease = nil
	case "history.batch":
		if err := owns(state, q); err != nil {
			return Result{}, err
		}
		if !validID(q.BatchID) || len(q.Lines) == 0 {
			return Result{}, ErrConflict
		}
		// The batch key survives a changed outer requestId after an ACK loss.
		batchHash := q
		batchHash.RequestID, batchHash.RequestHash = "", ""
		digest := HashRequest(batchHash)
		key := state.ID + ":" + q.Claim.LeaseID
		old, err := tx.Receipt(key, "history.batch", q.BatchID)
		if err == nil {
			if old.Hash != digest {
				return Result{}, ErrConflict
			}
			return old.Result, nil
		}
		if !errors.Is(err, ErrMissing) {
			return Result{}, err
		}
		head, err := Advance(q.ExpectedHead, q.Lines)
		if err != nil || head != q.ResultingHead || q.ExpectedHead != state.HistoryHead {
			return Result{}, ErrConflict
		}
		event, err := tx.Append(state.ID, q.ExpectedHead, q.Lines)
		if err != nil {
			return Result{}, err
		}
		state.HistoryHead = head
		state.UpdatedAt = now
		ApplyRecoveryProofs(state, state.recoveryProofs)
		result := Result{State: state, Event: event}
		if err := tx.PutReceipt(key, "history.batch", q.BatchID, Receipt{Hash: digest, Result: result}); err != nil {
			return Result{}, err
		}
		return result, nil
	case "live.publish":
		return s.livePublish(tx, state, c, q)
	case "start.reserve":
		return s.reserve(tx, caller, state, c, q, now)
	case "lease.upgrade", "lease.activate":
		return activate(tx, state, q, now)
	case "start_failed":
		return startFailed(state, q)
	case "checkpoint.progress":
		if owns(state, q) != nil || (q.CheckpointRequestID != "" && (state.CheckpointRequest == nil || state.CheckpointRequest.ID != q.CheckpointRequestID)) {
			return Result{}, ErrFenced
		}
		if (q.Stage != "LOCAL_CAPTURED" && q.Stage != "UPLOADING" && q.Stage != "FAILED") || len(q.Detail) > 1024 {
			return Result{}, ErrConflict
		}
		state.CheckpointSync = &CheckpointRequest{ID: q.CheckpointID, DeviceID: q.Runtime.DeviceID, CreatedAt: now, Stage: q.Stage, Detail: q.Detail}
		if q.CheckpointRequestID != "" {
			state.CheckpointRequest.Stage, state.CheckpointRequest.Detail = q.Stage, q.Detail
		}
		return Result{}, nil
	case "checkpoint.put":
		return s.checkpoint(ctx, tx, state, c, q)
	case "stop.evidence", "archive.stale":
		return stop(tx, state, q)
	case "fork.create", "branch.capture":
		return fork(tx, state, c, caller, q, now)
	default:
		// Unknown operations never fall back to a compatibility reducer.
		return Result{}, ErrUnsupported
	}
	return Result{}, nil
}

func reconcile(tx Transaction, state *State, q Request, now time.Time) (Result, error) {
	base, err := prefix(tx, state.ID, q.Base)
	if err != nil {
		return Result{}, err
	}
	if !base || !q.LocalHead.Valid() {
		return Result{}, ErrConflict
	}
	// Prove the local tail, not a caller-supplied content relationship.
	local, err := Advance(q.Base, q.Lines)
	if err != nil || local != q.LocalHead {
		return Result{}, ErrConflict
	}
	isPrefix, err := prefix(tx, state.ID, local)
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
	if q.WantLease && (result.Content == "synced" || result.Content == "adopt") {
		grant(state, q, "observed", now)
		result.Authority = "claim"
	}
	return result, nil
}

func (s *Service) reserve(tx Transaction, caller Caller, state *State, copy Copy, q Request, now time.Time) (Result, error) {
	if !validID(q.RunID) || !validID(q.ReservationID) || state.Reservation != nil || q.ExpectedHead != state.HistoryHead {
		return Result{}, ErrConflict
	}
	run, exists := state.Runs[q.RunID]
	if exists {
		if run.State != "pending" || state.CurrentRun != run.ID || run.Runtime != q.Runtime || (run.CopyID != "" && run.CopyID != q.Copy.ID) || run.Epoch != 0 || run.Evidence != nil {
			return Result{}, ErrConflict
		}
	}
	p := &Reservation{ID: q.ReservationID, RunID: q.RunID, Runtime: q.Runtime, CopyID: copy.ID, ExpectedHead: state.HistoryHead, CheckpointID: q.CheckpointID, ExpiresAt: now.Add(reservationDuration)}
	if state.Lease != nil {
		if err := owns(state, q); err != nil {
			return Result{}, err
		}
		if state.Lease.Mode != "observed" {
			return Result{}, ErrConflict
		}
		claim := state.Lease.Claim
		p.Observed = &claim
	} else if state.HistoryHead != EmptyHead() {
		// The reserved copy is the registered descriptor tx returned, never the request body.
		// The restore attempt is prechecked at the exact head. Execution verifies the native package,
		// code, lease, epoch, runtime and copy before the Agent starts.
		if err := CheckRestoreCheckpoint(state, q.CheckpointID); err != nil {
			return Result{}, err
		}
	}
	for _, r := range state.Runs {
		if r.State != "stop_unknown" {
			continue
		}
		if hasWorkspaceCheckpoint(*state) {
			return Result{}, ErrConflict
		}
		// Same-copy observed upgrade is not recovery, but an earlier unknown
		// managed Run on another runtime still needs explicit acknowledgement.
		if r.Runtime == q.Runtime && r.CopyID == copy.ID && p.Observed != nil {
			continue
		}
		if !s.allowRecovery(state.RepoKey) {
			return Result{}, ErrForbidden
		}
		if !caller.Admin || !q.RecoveryConfirmed {
			return Result{}, ErrRecoveryConfirmation
		}
	}
	state.Reservation = p
	// Freeze the policy into the Run. A later session-policy change cannot alter
	// what this Run already started under.
	policy := NormalizeTransportPolicy(state.TransportPolicy)
	if exists {
		run.State, run.CopyID, run.SessionAcquired = "starting", copy.ID, "unknown"
		run.TransportPolicy = policy
	} else {
		run = Run{ID: q.RunID, Runtime: q.Runtime, CopyID: copy.ID, State: "starting", SessionAcquired: "unknown", TransportPolicy: policy}
	}
	state.Runs[q.RunID] = run
	state.CurrentRun = q.RunID
	state.UpdatedAt = now
	if run.Origin == "hub" {
		copy, err := tx.Copy(q.Copy.ID)
		if err != nil {
			return Result{}, err
		}
		if err := bindDeviceCopy(tx, state, copy); err != nil {
			return Result{}, err
		}
	}
	return Result{}, nil
}

// A managed binding chooses one upload copy per logical session and device.
// Retained files from older runs remain available without competing for leases.
func bindDeviceCopy(tx Transaction, state *State, copy Copy) error {
	if state.DeviceCopies == nil {
		state.DeviceCopies = map[string]string{}
	}
	state.DeviceCopies[copy.DeviceID] = copy.ID
	rows, err := tx.Listening(copy.DeviceID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.LineageID != state.ID && row.CopyID != copy.ID {
			continue
		}
		row.Selected = row.CopyID == copy.ID || row.ID == copy.ID
		if row.Selected {
			row.LineageID, row.CopyID = state.ID, copy.ID
		}
		if err := tx.PutListening(row); err != nil {
			return err
		}
	}
	return nil
}

// CheckRestoreCheckpoint is the attempt precheck for a restore or a start. When id is empty it
// checks RestorableCheckpoint. It passes when the stored label allows an attempt and the checkpoint
// covers HistoryHead exactly. It grants no proof: a label never makes a checkpoint verified, and
// execution re-verifies the native package, CAS objects, code, lease, epoch, runtime and copy.
func CheckRestoreCheckpoint(state *State, id string) error {
	if id == "" {
		id = state.RestorableCheckpoint
	}
	cp, ok := state.Checkpoints[id]
	if !ok || !CanAttemptRestore(cp) || cp.CoversThrough != state.HistoryHead {
		return ErrCheckpointLag
	}
	return nil
}

func activate(tx Transaction, state *State, q Request, now time.Time) (Result, error) {
	p := state.Reservation
	if p == nil || p.ID != q.ReservationID || p.RunID != q.RunID || p.CopyID != q.Copy.ID || p.Runtime != q.Runtime {
		return Result{}, ErrFenced
	}
	if q.SessionAcquired != "yes" || !validID(q.ProcessHandle) {
		return Result{}, ErrConflict
	}
	if state.Runs[q.RunID].State != "starting" {
		return Result{}, ErrConflict
	}
	if p.Observed != nil {
		if q.Action != "lease.upgrade" || q.Claim != *p.Observed {
			return Result{}, ErrFenced
		}
		if err := owns(state, q); err != nil {
			return Result{}, err
		}
	} else {
		if q.Action != "lease.activate" || state.Lease != nil {
			return Result{}, ErrFenced
		}
		if state.HistoryHead != p.ExpectedHead {
			return Result{}, ErrCheckpointLag
		}
		if state.HistoryHead != EmptyHead() {
			copy, err := tx.Copy(p.CopyID)
			if errors.Is(err, ErrMissing) {
				return Result{}, ErrFenced
			}
			if err != nil {
				return Result{}, err
			}
			if copy.ID != p.CopyID {
				return Result{}, ErrFenced
			}
			if err := CheckRestoreCheckpoint(state, p.CheckpointID); err != nil {
				return Result{}, err
			}
		}
	}
	grant(state, q, "managed", now)
	state.Lease.RunID = q.RunID
	state.CurrentRun = q.RunID
	r := state.Runs[q.RunID]
	r.Epoch, r.State, r.SessionAcquired, r.ProcessHandle = state.Epoch, "running", "yes", q.ProcessHandle
	state.Runs[r.ID] = r
	state.Reservation = nil
	return Result{}, nil
}

func startFailed(state *State, q Request) (Result, error) {
	r, ok := state.Runs[q.RunID]
	if !ok || r.Runtime != q.Runtime || r.CopyID != q.Copy.ID || r.State != "starting" || q.Failure == nil {
		return Result{}, ErrFenced
	}
	f := *q.Failure
	switch f.Reason {
	case "native_busy", "auth_required", "version_incompatible", "workspace_invalid", "process_exited", "unknown":
	default:
		return Result{}, ErrConflict
	}
	if f.SessionAcquired != "yes" && f.SessionAcquired != "never" && f.SessionAcquired != "unknown" {
		return Result{}, ErrConflict
	}
	safe := f.ProcessState == "not_created" || f.ProcessState == "created_exited_tree_zero"
	if !safe && f.ProcessState != "created_alive_or_unknown" {
		return Result{}, ErrConflict
	}
	if f.ProcessState == "not_created" && f.SessionAcquired != "never" {
		return Result{}, ErrConflict
	}
	if f.Reason == "native_busy" && f.SessionAcquired != "never" {
		return Result{}, ErrConflict
	}
	r.Failure, r.SessionAcquired = &f, f.SessionAcquired
	r.State = "stop_unknown"
	if safe {
		r.State = "failed"
		if f.SessionAcquired == "never" {
			r.State = "not_started"
		}
		if state.Reservation != nil && state.Reservation.RunID == r.ID {
			state.Reservation = nil
		}
	}
	state.Runs[r.ID] = r
	return Result{}, nil
}

// runFail records a preparation failure before any lease or process claim.
// It fills the gap between start intent and start.reserve/init.reserve.
func runFail(state *State, q Request, now time.Time) (Result, error) {
	r, ok := state.Runs[q.RunID]
	if !ok || r.Runtime != q.Runtime || q.Failure == nil || r.Evidence != nil {
		return Result{}, ErrFenced
	}
	if r.State != "pending" && r.State != "initializing" {
		return Result{}, ErrConflict
	}
	f := *q.Failure
	switch f.Reason {
	case "preparation_failed", "native_busy", "auth_required", "version_incompatible", "workspace_invalid", "process_exited", "unknown":
	default:
		return Result{}, ErrConflict
	}
	if f.SessionAcquired != "yes" && f.SessionAcquired != "never" && f.SessionAcquired != "unknown" {
		return Result{}, ErrConflict
	}
	safe := f.ProcessState == "not_created" || f.ProcessState == "created_exited_tree_zero"
	if !safe && f.ProcessState != "created_alive_or_unknown" {
		return Result{}, ErrConflict
	}
	if f.ProcessState == "not_created" && f.SessionAcquired != "never" {
		return Result{}, ErrConflict
	}
	r.Failure, r.SessionAcquired = &f, f.SessionAcquired
	switch {
	case !safe:
		r.State = "stop_unknown"
	case f.SessionAcquired == "never":
		r.State = "not_started"
	default:
		r.State = "failed"
	}
	state.Runs[r.ID] = r
	if safe && state.Reservation != nil && state.Reservation.RunID == r.ID {
		state.Reservation = nil
	}
	state.UpdatedAt = now
	return Result{}, nil
}

func (s *Service) checkpoint(ctx context.Context, tx Transaction, state *State, copy Copy, q Request) (Result, error) {
	if q.Checkpoint == nil {
		return Result{}, ErrConflict
	}
	cp := *q.Checkpoint
	if !cp.CoversThrough.Valid() {
		return Result{}, ErrConflict
	}
	if !validID(cp.ID) || !ValidHash(cp.Manifest) || cp.Claim != q.Claim || cp.Claim.Runtime != q.Runtime || cp.Claim.CopyID != copy.ID {
		return Result{}, ErrConflict
	}
	if cp.Recoverability != "partial" && cp.Recoverability != "verified" {
		return Result{}, ErrConflict
	}
	if cp.CaptureMode != "live" && cp.CaptureMode != "quiesced" {
		return Result{}, ErrConflict
	}
	if cp.NativeCut.Offset < 0 || cp.NativeCut.Records < 0 || !ValidHash(cp.NativeCut.Hash) || !validID(cp.NativeCut.AdapterVersion) {
		return Result{}, ErrConflict
	}
	if cp.Claim.Epoch <= 0 || cp.Claim.Epoch > state.Epoch {
		return Result{}, ErrFenced
	}
	if existing, exists := state.Checkpoints[cp.ID]; exists {
		// Old deterministic IDs remain readable and exact retries remain valid,
		// but an ID never substitutes for proof of identical snapshot contents.
		// In particular do not clear a manual save intent for a conflicting body.
		if existing.Recoverability == "deleting" || !SameCheckpointContent(existing, cp) {
			return Result{}, ErrConflict
		}
		if !existing.Archived && q.CheckpointRequestID != "" && state.CheckpointRequest != nil && state.CheckpointRequest.ID == q.CheckpointRequestID {
			state.CheckpointRequest = nil
		}
		if owns(state, q) == nil {
			state.CheckpointSync = nil
		}
		linkStoppedCheckpoint(state, copy, existing)
		refreshRestorable(state)
		return Result{Archived: existing.Archived}, nil
	}
	cp.Archived = owns(state, q) != nil
	// A frozen final package can finish after ordinary stop released the lease.
	sameObserver := state.Lease != nil && state.Lease.Mode == "observed" && state.Lease.Runtime == cp.Claim.Runtime && state.Lease.CopyID == copy.ID
	idleFinal := (state.Lease == nil && state.Epoch == cp.Claim.Epoch) || sameObserver
	if cp.Archived && idleFinal && state.IssuedClaims[cp.Claim.LeaseID] == cp.Claim {
		r := state.Runs[state.CurrentRun]
		if r.State == "stopped" && r.Evidence != nil && r.Runtime == cp.Claim.Runtime && r.CopyID == copy.ID && r.Evidence.FinalHistory == cp.CoversThrough && state.HistoryHead == cp.CoversThrough {
			cp.Archived = false
		}
	}

	if !cp.Archived {
		ok, err := prefix(tx, state.ID, cp.CoversThrough)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{}, ErrConflict
		}
	} else {
		// Only an issued lease can archive, including an expired observation
		// lease. Archival cannot manufacture a new writer claim.
		if state.IssuedClaims[cp.Claim.LeaseID] != cp.Claim {
			return Result{}, ErrFenced
		}
	}
	if cp.Recoverability == "verified" {
		// A verified checkpoint must cover the head exactly. Anything else is a lag, not a
		// claim the Hub will name as recoverable.
		if cp.CoversThrough != state.HistoryHead {
			return Result{}, ErrCheckpointLag
		}
		if s.verify == nil {
			return Result{}, ErrUnsupported
		}
	}
	if s.verify != nil {
		if err := s.verify(ctx, copy, cp); err != nil {
			return Result{}, err
		}
	}
	if err := tx.Pin(*state, copy, cp); err != nil {
		return Result{}, err
	}
	if !cp.Archived {
		state.CheckpointSync = nil
	}
	cp.SavedAt = s.now().UTC()
	state.Checkpoints[cp.ID] = cp
	if !cp.Archived && q.CheckpointRequestID != "" && state.CheckpointRequest != nil && state.CheckpointRequest.ID == q.CheckpointRequestID {
		state.CheckpointRequest = nil
	}
	linkStoppedCheckpoint(state, copy, cp)

	refreshRestorable(state)
	return Result{Archived: cp.Archived}, nil
}

func hasWorkspaceCheckpoint(state State) bool {
	for _, cp := range state.Checkpoints {
		if cp.Workspace != nil {
			return true
		}
	}
	return false
}

// linkStoppedCheckpoint fills only an exact source-run link, never a later
// observation epoch's package or an archived snapshot. Existing final bindings
// are not replaced by another snapshot just because the canonical head matches.
func linkStoppedCheckpoint(state *State, copy Copy, cp Checkpoint) {
	if cp.Archived || cp.Claim.CopyID != copy.ID {
		return
	}
	r, ok := state.Runs[state.CurrentRun]
	if !ok || r.State != "stopped" || r.Evidence == nil || r.CopyID != copy.ID ||
		r.Runtime != cp.Claim.Runtime || r.Epoch != cp.Claim.Epoch ||
		r.Evidence.RunID != r.ID || r.Evidence.EpochAtStop != r.Epoch ||
		r.Evidence.FinalHistory != cp.CoversThrough {
		return
	}
	if r.Evidence.CheckpointID != "" && r.Evidence.CheckpointID != cp.ID {
		return
	}
	proof := *r.Evidence
	proof.CheckpointID = cp.ID
	r.Evidence = &proof
	state.Runs[r.ID] = r
}

// refreshRestorable names the checkpoint that makes the current head restorable. An attempt is
// allowed for an unarchived checkpoint whose label is partial or verified and whose CoversThrough
// equals HistoryHead exactly. The name is a hint only and grants no proof. When several qualify, the
// latest saved workspace wins, then the smallest ID. Without an exact match, nothing is named.
func refreshRestorable(state *State) {
	state.RestorableCheckpoint, state.Restorable = "", false
	var candidates []string
	for id, cp := range state.Checkpoints {
		if !CanAttemptRestore(cp) || cp.CoversThrough != state.HistoryHead {
			continue
		}
		candidates = append(candidates, id)
	}
	state.RestorableCheckpoint = preferredCheckpoint(state, candidates)
	state.Restorable = state.RestorableCheckpoint != ""
}

// betterBranchCheckpoint orders fork candidates deterministically: more records, then
// a later offset, then the chain hash, then the smallest ID. Map iteration order never
// decides the choice.
func betterBranchCheckpoint(a, b Checkpoint) bool {
	if a.CoversThrough.Records != b.CoversThrough.Records {
		return a.CoversThrough.Records > b.CoversThrough.Records
	}
	if a.CoversThrough.Offset != b.CoversThrough.Offset {
		return a.CoversThrough.Offset > b.CoversThrough.Offset
	}
	if a.CoversThrough.Hash != b.CoversThrough.Hash {
		return a.CoversThrough.Hash > b.CoversThrough.Hash
	}
	return a.ID < b.ID
}

func stop(tx Transaction, state *State, q Request) (Result, error) {
	p := q.Evidence
	if p == nil || len(p.ExitError) > 1024 || p.LegacyCursor != nil || !validID(p.ID) || p.RunID != q.RunID || !p.InputClosed || !sessions.ValidStopSupervisor(p.Supervisor) || p.ActiveProcesses == nil || *p.ActiveProcesses != 0 {
		return Result{}, ErrConflict
	}
	r, ok := state.Runs[q.RunID]
	if !ok || r.Runtime != q.Runtime || r.CopyID != q.Copy.ID || p.EpochAtStop != r.Epoch || r.State == "not_started" {
		return Result{}, ErrFenced
	}
	if r.Evidence != nil {
		return Result{}, ErrConflict
	}
	// A connect-only Run uploaded no history, so it cannot name a local final
	// head. Its evidence names the Hub head it stopped at and carries no
	// checkpoint; such evidence never satisfies handoff, restore or recoverability.
	if p.HistoryUnsynced {
		if p.CheckpointID != "" || p.FinalHistory != state.HistoryHead {
			return Result{}, ErrConflict
		}
	} else if !p.FinalHistory.Valid() {
		return Result{}, ErrConflict
	}
	if p.CheckpointID != "" {
		cp, ok := state.Checkpoints[p.CheckpointID]
		if !ok || cp.Claim != q.Claim || cp.CoversThrough != p.FinalHistory {
			return Result{}, ErrCheckpointLag
		}
	}
	active := state.Lease != nil && state.Lease.RunID == r.ID && owns(state, q) == nil
	if state.Lease != nil && state.Lease.RunID == r.ID && !active {
		return Result{}, ErrFenced
	}
	if q.Action == "archive.stale" && active {
		return Result{}, ErrConflict
	}
	if active && p.FinalHistory != state.HistoryHead {
		return Result{}, ErrConflict
	}
	// Old evidence establishes the old process fact only. Its local tail may
	// diverge and must not move the current lineage head or release its lease.
	r.State, r.Evidence = "stopped", p
	if p.ExitError != "" {
		r.Failure = &StartFailure{Reason: "process_exited", ProcessState: "created_exited_tree_zero", SessionAcquired: r.SessionAcquired, Message: p.ExitError}
	}
	state.Runs[r.ID] = r
	if active {
		state.Lease = nil
	}
	if state.Reservation != nil && state.Reservation.RunID == r.ID {
		state.Reservation = nil
	}
	return Result{Archived: !active}, nil
}

func fork(tx Transaction, state *State, copy Copy, caller Caller, q Request, now time.Time) (Result, error) {
	if state.HiddenBranch() {
		return Result{}, ErrConflict
	}
	if !validID(q.ForkID) || !validID(q.ForkCopyID) || q.ForkID == state.ID || q.ForkCopyID == copy.ID {
		return Result{}, ErrConflict
	}
	if state.Lease != nil && state.Lease.CopyID == copy.ID {
		return Result{}, ErrConflict
	}
	if state.Reservation != nil && state.Reservation.CopyID == copy.ID {
		return Result{}, ErrConflict
	}
	cp, ok := state.Checkpoints[q.CheckpointID]
	for _, run := range state.Runs {
		if run.State == "stop_unknown" && hasWorkspaceCheckpoint(*state) {
			return Result{}, ErrConflict
		}
	}
	if q.CheckpointID != "" && (!ok || cp.Archived || (cp.Workspace != nil && !CanAttemptRestore(cp)) || cp.CoversThrough != q.Base) {
		return Result{}, ErrConflict
	}
	if q.CheckpointID == "" {
		ok, err := prefix(tx, state.ID, q.Base)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{}, ErrConflict
		}
		cp.CoversThrough = q.Base
	}
	if q.HistoryGap && !caller.Admin {
		return Result{}, ErrForbidden
	}
	if _, err := tx.State(q.ForkID); !errors.Is(err, ErrMissing) {
		if err != nil {
			return Result{}, err
		}
		return Result{}, ErrConflict
	}
	if _, err := tx.Copy(q.ForkCopyID); !errors.Is(err, ErrMissing) {
		if err != nil {
			return Result{}, err
		}
		return Result{}, ErrConflict
	}
	if err := inheritForkMetadata(tx, state); err != nil {
		return Result{}, err
	}
	title, agent := sessionMetadata(*state)
	child := State{ID: q.ForkID, RepoKey: state.RepoKey, Title: title + "（分支）", Agent: agent, UpdatedAt: now, HistoryHead: cp.CoversThrough, Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{cp.ID: cp}, IssuedClaims: map[string]Claim{}, Parent: &Parent{LineageID: state.ID, CheckpointID: cp.ID, Head: cp.CoversThrough}, HistoryGap: q.HistoryGap, Open: true}
	if q.Action == "branch.capture" || !caller.Admin {
		child.Branch = &CheckpointBranch{Status: "pending", DeviceID: copy.DeviceID, CreatedAt: now}
		child.CheckpointRequest = &CheckpointRequest{ID: newID(), DeviceID: copy.DeviceID, CreatedAt: now}
	}
	child.ProjectID = state.ProjectID
	if path := state.DeviceWorkspaces[copy.DeviceID]; path != "" {
		child.DeviceWorkspaces = map[string]string{copy.DeviceID: path}
	}
	if id := state.WorkspaceBindings[copy.DeviceID]; id != "" {
		child.WorkspaceBindings = map[string]string{copy.DeviceID: id}
	}
	if q.CheckpointID == "" {
		child.Checkpoints = map[string]Checkpoint{}
	}
	if err := tx.PutState(child); err != nil {
		return Result{}, err
	}
	if err := tx.ForkHistory(state.ID, child.ID, cp.CoversThrough); err != nil {
		return Result{}, err
	}
	// The physical instance keeps its registration. The new fork copy identity
	// supersedes it atomically; the old identity cannot upload either lineage.
	copy.LineageID = ""
	if err := tx.PutCopy(copy); err != nil {
		return Result{}, err
	}
	childCopy := copy
	childCopy.ID, childCopy.LineageID = q.ForkCopyID, child.ID
	if err := tx.PutCopy(childCopy); err != nil {
		return Result{}, err
	}
	rows, err := tx.Listening(copy.DeviceID)
	if err != nil {
		return Result{}, err
	}
	for _, row := range rows {
		if row.CopyID != copy.ID && row.ID != copy.ID {
			continue
		}
		row.CopyID, row.LineageID, row.Selected = childCopy.ID, child.ID, true
		if err := tx.PutListening(row); err != nil {
			return Result{}, err
		}
	}
	if state.DeviceCopies[copy.DeviceID] == copy.ID {
		delete(state.DeviceCopies, copy.DeviceID)
	}
	if err := bindDeviceCopy(tx, &child, childCopy); err != nil {
		return Result{}, err
	}
	// Reuse only already pinned parent objects, preserving the parent's owner.
	if q.CheckpointID != "" {
		if err := tx.Pin(child, Copy{DeviceID: cp.Claim.Runtime.DeviceID, NativeKey: copy.NativeKey}, cp); err != nil {
			return Result{}, err
		}
	}
	q.Copy.ID = childCopy.ID
	grant(&child, q, "observed", now)
	refreshRestorable(&child)
	if err := tx.PutState(child); err != nil {
		return Result{}, err
	}
	return Result{State: &child, Copy: &childCopy, Content: "fork", Authority: "claim"}, nil
}
