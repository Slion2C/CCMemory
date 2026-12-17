package lineage

import (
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
	// remoteControl reports whether a remote-only controller is attached.
	remoteControl func(lineageID string) bool
	// capabilities is the complete Snapshot list: the built-in live behavior
	// first, then the validated extras this process actually implements.
	capabilities []string
	// summaryCleanup removes handoff summary bodies after a session delete
	// committed. Digests are captured inside the same transaction as the
	// cascade so a concurrently created handoff cannot leak a body.
	summaryCleanup func(context.Context, []string) error
	// agents is the injected Agent catalogue for cross-agent handoff targets.
	agents AgentLookup
	// AutoListen enables continuous observed-lease listening on imported/stopped
	// sessions. Default is false (on-demand sync only).
	AutoListen bool
}

type Options struct {
	Now              func() time.Time
	VerifyCheckpoint CheckpointVerifier
	// A deployment can prohibit unproven recovery for selected repositories.
	AllowRecovery func(repoKey string) bool
	RemoteControl func(lineageID string) bool
	// AutoListen enables continuous observed-lease listening. Default is false.
	AutoListen bool
	// ExtraCapabilities names optional behavior implemented by the composition
	// root, such as a native-state engine that can read a v2 attachment closure.
	// Names are opaque here: core validates only their portable plain-ID shape,
	// never a fixed catalogue, so it does not import app or transport packages.
	// Empty keeps the historical two-capability Snapshot exactly.
	ExtraCapabilities []string
	// SummaryCleanup deletes the content-addressed handoff summaries owned by a
	// deleted lineage. The store captures digests inside the delete transaction
	// and this callback runs after it commits. Nil leaves bodies untouched.
	SummaryCleanup func(ctx context.Context, digests []string) error
	// HandoffAgents is the injected Agent catalogue used to validate and name
	// cross-agent handoff targets. Nil rejects every handoff target.
	HandoffAgents AgentLookup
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
	return &Service{
		store: store, now: opts.Now, verify: opts.VerifyCheckpoint,
		allowRecovery: opts.AllowRecovery, remoteControl: opts.RemoteControl, capabilities: capabilities,
		summaryCleanup: opts.SummaryCleanup, agents: opts.HandoffAgents,
		AutoListen: opts.AutoListen,
	}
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

// readTransaction runs one pure read callback. A store with a multip-reader
// pool serves it without touching the single writer connection; a legacy store
// (usually a test double) degrades to the historical write transaction, where the
// callback still only reads. The fallback keeps old doubles working unchanged.
func (s *Service) readTransaction(ctx context.Context, fn func(ReadTransaction) error) error {
	if rs, ok := s.store.(ReadStore); ok {
		return rs.ProtocolReadTransaction(ctx, fn)
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		return fn(tx)
	})
}

// persistReadFences writes back the clock/runtime fences a read sampled in
// memory. A pure read never writes while the state it projected is unchanged;
// when a lease actually expired (or a legacy fork metadata repair was displayed)
// one short write transaction persists the transition, preserving the historical
// behavior without growing the WAL on every idle poll.
//
// The write re-reads each state and re-applies the same fences, so it can never
// clobber a newer concurrent transition with the stale read snapshot.
func (s *Service) persistReadFences(ctx context.Context, changed []State, repairForkMetadata bool) error {
	if len(changed) == 0 {
		return nil
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		for _, seen := range changed {
			state, err := tx.State(seen.ID)
			if errors.Is(err, ErrMissing) {
				continue
			}
			if err != nil {
				return err
			}
			before, err := persistedStateKey(state)
			if err != nil {
				return err
			}
			if repairForkMetadata {
				if err := inheritForkMetadata(tx, &state); err != nil {
					return err
				}
			}
			if err := Expire(tx, &state, s.now().UTC()); err != nil {
				return err
			}
			if err := putStateIfChanged(tx, &state, before); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) Snapshot(ctx context.Context, caller Caller) (Snapshot, error) {
	capabilities := append([]string(nil), s.capabilities...)
	if len(capabilities) == 0 {
		// A Service constructed by a test without New still advertises the
		// historical behavior instead of silently dropping it.
		capabilities = []string{CapabilityLivePrefixFence, CapabilityLiveQuotaStatus}
	}
	out := Snapshot{States: []State{}, Copies: []Copy{}, Replacements: []RuntimeReplacement{}, Capabilities: capabilities}
	var changed []State
	err := s.readTransaction(ctx, func(tx ReadTransaction) error {
		if caller.Principal == "" {
			return ErrForbidden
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
				// The clock/runtime fences are sampled in memory only. A read must
				// not rewrite the lineage row; when a fence actually changes the
				// stored state, persistReadFences commits it after the read.
				before, err := persistedStateKey(state)
				if err != nil {
					return err
				}
				if err := Expire(tx, &state, s.now().UTC()); err != nil {
					return err
				}
				out.States = append(out.States, state)
				visible[state.ID] = true
				after, err := persistedStateKey(state)
				if err != nil {
					return err
				}
				if after != before {
					changed = append(changed, state)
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
	if err == nil {
		err = s.persistReadFences(ctx, changed, false)
	}
	return out, err
}

func (s *Service) History(ctx context.Context, caller Caller, id string, after int64, limit int) (HistoryPage, error) {
	if after < 0 || limit < 1 || limit > 256 {
		return HistoryPage{}, ErrConflict
	}
	var page HistoryPage
	err := s.readTransaction(ctx, func(tx ReadTransaction) error {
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
func currentRuntime(tx RuntimeReader, r Runtime) error {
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
				pruneIssuedClaims(&state)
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
	var changed []State
	err := s.readTransaction(ctx, func(tx ReadTransaction) error {
		var err error
		state, err = tx.State(id)
		if err != nil {
			return err
		}
		if !allowed(caller, state.RepoKey) {
			return ErrForbidden
		}
		// Expire samples the same fences a write would, but a read never
		// persists them: the next protocol action applies them in its own
		// transaction. A fence that actually changed is committed afterwards.
		before, err := persistedStateKey(state)
		if err != nil {
			return err
		}
		if err = Expire(tx, &state, s.now().UTC()); err != nil {
			return err
		}
		after, err := persistedStateKey(state)
		if err != nil {
			return err
		}
		if after != before {
			changed = append(changed, state)
		}
		return nil
	})
	if err == nil {
		err = s.persistReadFences(ctx, changed, false)
	}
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
	if caller.DeviceID == "" && q.Action != "runtime.register" && q.Action != "start.reserve" && q.Action != "lineage.create" && q.Action != "fork.create" && q.Action != "run.stop" && q.Action != "session.policy" {
		return Result{}, ErrForbidden
	}
	if q.Action == "lineage.create" {
		// The transport policy is a privacy contract: an unknown value is refused
		// before any row is created instead of defaulting to sync.
		if !ValidTransportPolicy(NormalizeTransportPolicy(q.TransportPolicy)) {
			return Result{}, ErrInvalid
		}
	}
	hash := HashRequest(q)
	if q.RequestHash != "" && q.RequestHash != hash {
		return Result{}, ErrConflict
	}
	// checkpoint.put/audit prove their CAS and Git evidence outside the writer:
	// a read-only pre-check, then the verifier with no transaction open. The
	// short write transaction below only re-checks the fences and commits.
	verification, err := s.preverifyCheckpoint(ctx, caller, q, hash)
	if err != nil {
		return Result{}, err
	}
	apply := s
	if verification != nil {
		apply = s.withCheckpointVerificationGate(verification)
	}
	var result Result
	err = s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		now := s.now().UTC() // sample AFTER entering the serialized transaction
		if q.Action != "runtime.register" {
			// Live publishing is authored by the device itself. Administrators may
			// manage other protocol actions, but never publish on another device's behalf.
			if caller.DeviceID != q.Runtime.DeviceID && (!caller.Admin || q.Action == "live.publish") {
				return ErrForbidden
			}
			// Old runtimes may archive evidence for their own Run; they cannot
			// mutate any current authority. All other actions require generation.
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
				state = State{ID: q.LineageID, RepoKey: q.RepoKey, HistoryHead: EmptyHead(), Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{}}
				// Persist the operator's policy with the creation itself. An empty
				// request keeps the historical empty representation, which reads as
				// sync, so old lineages remain wire-compatible.
				if q.TransportPolicy != "" {
					state.TransportPolicy = NormalizeTransportPolicy(q.TransportPolicy)
					state.TransportPolicyVersion = TransportPolicyVersion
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
			result = replayReceiptResult(old, state)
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
			// Bound the claim history on every accepted write: only the active
			// lease claim and the newest grants can still be referenced.
			pruneIssuedClaims(&state)
			// The pre-flight decision was made under this lease and epoch. If a
			// concurrent grant moved them the proof no longer describes this
			// authority, so the write is fenced and the Runner retries.
			if verification != nil {
				if err := verification.checkLeaseUnchanged(state); err != nil {
					return err
				}
			}
			result, err = apply.transition(ctx, tx, caller, &state, q, now)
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
		return tx.PutReceipt(caller.Principal, q.Action, q.RequestID, storedReceipt(q.Action, hash, q.Version, result))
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
// It only reads the runtime row, so both a write transaction and a pure read
// transaction can sample the same fences; a read keeps the result in memory.
func Expire(tx RuntimeReader, state *State, now time.Time) error {
	// Persist legacy ownership before dropping an expired runtime or lease.
	state.MaintenanceDeviceID = state.MaintenanceDevice()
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
		if !now.Before(l.ExpiresAt) || err != nil || (l.Mode == "observed" && !state.CanObserve(l.Runtime.DeviceID)) {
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
	if r := state.SyncRequest; r != nil && !now.Before(r.CreatedAt.Add(checkpointRequestDuration)) {
		// Keep a failed marker instead of clearing the request: the UI must be
		// able to explain why "同步中" ended and offer a retry. Clearing it made
		// the import look like it completed with no history.
		r.Stage = "FAILED"
		r.Detail = "Runner 未在时限内完成同步"
	}
	return nil
}

func owns(state *State, q Request) error {
	if state.Lease == nil || state.Lease.Claim != q.Claim || q.Claim.Runtime != q.Runtime || q.Copy.ID != q.Claim.CopyID {
		return ErrFenced
	}
	return nil
}

func boundCopy(tx interface{ Copy(string) (Copy, error) }, state *State, q Request) (Copy, error) {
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

func prefix(tx HistoryTx, id string, head Head) (bool, error) {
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
	state.MaintenanceDeviceID = state.MaintenanceDevice()
	if mode == "managed" || state.MaintenanceDeviceID == "" {
		state.MaintenanceDeviceID = q.Runtime.DeviceID
	}
	state.Epoch++
	state.Lease = &Lease{Claim: Claim{LeaseID: newID(), Epoch: state.Epoch, Runtime: q.Runtime, CopyID: q.Copy.ID}, Mode: mode, Base: state.HistoryHead, ExpiresAt: now.Add(leaseDuration)}
	state.IssuedClaims[state.Lease.LeaseID] = state.Lease.Claim
	pruneIssuedClaims(state)
}

func (s *Service) transition(ctx context.Context, tx Transaction, caller Caller, state *State, q Request, now time.Time) (Result, error) {
	if state.HiddenBranch() && (q.Action == "start.reserve" || q.Action == "init.reserve") {
		return Result{}, ErrConflict
	}
	if next, handled, err := DecideWorkspace(*state, q); handled {
		if err != nil {
			return Result{}, err
		}
		*state = next
		return Result{}, nil
	}
	if next, handled, err := DecideLineageCreate(*state, q); handled {
		if err != nil {
			return Result{}, err
		}
		*state = next
		return Result{}, nil
	}
	if q.Action == "copy.register" {
		old, err := tx.Copy(q.Copy.ID)
		existing := err == nil
		if err != nil && !errors.Is(err, ErrMissing) {
			return Result{}, err
		}
		decision, handled, err := DecideCopyRegister(*state, q, old, existing)
		if handled {
			if err != nil {
				return Result{}, err
			}
			if err := s.applyDecision(ctx, tx, state, decision); err != nil {
				return Result{}, err
			}
			c := q.Copy
			return Result{Copy: &c}, nil
		}
	}
	if decision, handled, err := DecideCheckpoint(*state, q); handled {
		if err != nil {
			return Result{}, err
		}
		if err := s.applyDecision(ctx, tx, state, decision); err != nil {
			return Result{}, err
		}
		return Result{}, nil
	}
	if q.Action == "workspace.bind" {
		catalog, err := tx.WorkspaceCatalog()
		if err != nil {
			return Result{}, err
		}
		decision, handled, err := DecideWorkspaceBind(*state, q, catalog, now)
		if handled {
			if err != nil {
				return Result{}, err
			}
			if err := s.applyDecision(ctx, tx, state, decision); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
	}
	if decision, handled, err := DecideSync(*state, q, now); handled {
		if err != nil {
			return Result{}, err
		}
		if err := s.applyDecision(ctx, tx, state, decision); err != nil {
			return Result{}, err
		}
		return Result{}, nil
	}
	if strings.HasPrefix(q.Action, "init.") {
		in := InitInputs{Caller: caller, AllowRecovery: s.allowRecovery, Now: now, AutoListen: s.AutoListen}
		if q.Action == "init.bind_copy" {
			c, err := boundCopy(tx, state, q)
			if err != nil {
				return Result{}, err
			}
			rows, err := tx.Listening(c.DeviceID)
			if err != nil {
				return Result{}, err
			}
			in.Bound, in.BoundOK, in.Listening = c, true, rows
		}
		decision, handled, err := DecideInit(*state, q, in)
		if handled {
			if err != nil {
				return Result{}, err
			}
			if err := s.applyDecision(ctx, tx, state, decision); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
	}
	if q.Action == "start.reserve" {
		// The reserved copy is the registered descriptor tx returned, never the
		// request body. An unregistered or mismatched target is refused before
		// any decision.
		c, err := boundCopy(tx, state, q)
		if err != nil {
			return Result{}, err
		}
		in := ReserveInputs{Caller: caller, AllowRecovery: s.allowRecovery, Now: now, Bound: c, BoundOK: true, AutoListen: s.AutoListen}
		if state.Runs[q.RunID].Origin == "hub" {
			rows, err := tx.Listening(c.DeviceID)
			if err != nil {
				return Result{}, err
			}
			in.Listening = rows
		}
		decision, handled, err := DecideReserve(*state, q, in)
		if handled {
			if err != nil {
				return Result{}, err
			}
			if err := s.applyDecision(ctx, tx, state, decision); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
	}
	if q.Action == "run.fail" {
		decision, handled, err := DecideRun(*state, q, Copy{}, now)
		if !handled {
			return Result{}, ErrUnsupported
		}
		if err != nil {
			return Result{}, err
		}
		if err := s.applyDecision(ctx, tx, state, decision); err != nil {
			return Result{}, err
		}
		return Result{}, nil
	}
	if q.Action == "session.policy" {
		return setTransportPolicy(state, caller, q, now)
	}
	c, err := boundCopy(tx, state, q)
	if err != nil {
		return Result{}, err
	}
	if state.ConnectOnly() && connectOnlyContentAction(q.Action) {
		return Result{}, ErrTransportPolicy
	}
	if connectOnlyContentAction(q.Action) && s.remoteControlPaused(state.ID) {
		return Result{}, ErrRemoteControl
	}
	if q.Action == "checkpoint.put" {
		decision, handled, err := DecideCheckpointPut(*state, q, c, func(records int64) (Head, error) {
			return tx.HeadAt(state.ID, records)
		}, now)
		if handled {
			if err != nil {
				return Result{}, err
			}
			if err := s.applyDecision(ctx, tx, state, decision); err != nil {
				return Result{}, err
			}
			return decision.Result, nil
		}
	}
	if decision, handled, err := DecideStop(*state, q); handled {
		if err != nil {
			return Result{}, err
		}
		if err := s.applyDecision(ctx, tx, state, decision); err != nil {
			return Result{}, err
		}
		return decision.Result, nil
	}
	if q.Action == "history.batch" {
		key := state.ID + ":" + q.Claim.LeaseID
		existing, err := tx.Receipt(key, "history.batch", q.BatchID)
		var previous *Receipt
		if err == nil {
			previous = &existing
		} else if !errors.Is(err, ErrMissing) {
			return Result{}, err
		}
		decision, handled, err := DecideHistoryBatch(*state, q, c, previous, now)
		if handled {
			if err != nil {
				return Result{}, err
			}
			result := decision.Result
			// The committed state must be part of both receipts, not only the
			// caller-keyed one. Set it before the effects that persist them.
			*state = decision.State
			result.State = state
			for _, effect := range decision.Effects {
				if effect.Append != nil {
					event, err := tx.Append(effect.Append.LineageID, effect.Append.Expected, effect.Append.Lines)
					if err != nil {
						return Result{}, err
					}
					result.Event = event
				}
				if effect.PutReceipt != nil {
					receipt := storedReceipt(effect.PutReceipt.Action, effect.PutReceipt.Receipt.Hash, q.Version, result)
					if err := tx.PutReceipt(effect.PutReceipt.Key, effect.PutReceipt.Action, effect.PutReceipt.BatchID, receipt); err != nil {
						return Result{}, err
					}
				}
			}
			return result, nil
		}
	}
	if q.Action == "observer.register" || q.Action == "reconcile" {
		decision, handled, err := DecideObserve(*state, q, c, func(records int64) (Head, error) {
			return tx.HeadAt(state.ID, records)
		}, now)
		if handled {
			if err != nil {
				return Result{}, err
			}
			if err := s.applyDecision(ctx, tx, state, decision); err != nil {
				return Result{}, err
			}
			return decision.Result, nil
		}
	}
	if decision, handled, err := DecideRun(*state, q, c, now); handled {
		if err != nil {
			return Result{}, err
		}
		if err := s.applyDecision(ctx, tx, state, decision); err != nil {
			return Result{}, err
		}
		return Result{}, nil
	}
	if q.Action == "fork.create" || q.Action == "branch.capture" {
		rows, err := tx.Listening(c.DeviceID)
		if err != nil {
			return Result{}, err
		}
		decision, handled, err := DecideFork(*state, q, c, caller, now,
			func(id string) (State, error) { return tx.State(id) },
			func(id string) (Copy, error) { return tx.Copy(id) },
			func(records int64) (Head, error) { return tx.HeadAt(state.ID, records) },
			rows, s.agents)
		if handled {
			if err != nil {
				return Result{}, err
			}
			if err := s.applyDecision(ctx, tx, state, decision); err != nil {
				return Result{}, err
			}
			return decision.Result, nil
		}
	}
	if q.Action == "live.publish" {
		var previous *Receipt
		head := LiveHead{}
		headExists := false
		if q.Live != nil {
			old, err := tx.LiveBatch(state.ID, q.Live.Kind, q.Live.BatchID)
			if err == nil {
				previous = &old
			} else if !errors.Is(err, ErrMissing) {
				return Result{}, err
			}
			head, err = tx.LiveHead(state.ID, c.ID, q.Live.Kind)
			if err == nil {
				headExists = true
			} else if !errors.Is(err, ErrMissing) {
				return Result{}, err
			}
		}
		decision, handled, err := DecideLivePublish(*state, q, c, previous, head, headExists, func(sha string, size int64, kind string) (bool, error) {
			return tx.ObjectOwned(*state, c, sha, size, kind)
		}, func(records int64) (Head, error) {
			return tx.HeadAt(state.ID, records)
		}, now)
		if handled {
			if err != nil {
				return Result{}, err
			}
			if err := s.applyDecision(ctx, tx, state, decision); err != nil {
				return Result{}, err
			}
			return decision.Result, nil
		}
	}
	// Unknown operations never fall back to a compatibility reducer.
	return Result{}, ErrUnsupported
}

func (s *Service) applyDecision(ctx context.Context, tx Transaction, state *State, d Decision) error {
	for _, effect := range d.Effects {
		switch {
		case effect.Unpin != nil:
			if err := tx.UnpinWorkspace(effect.Unpin.State, effect.Unpin.Checkpoint); err != nil {
				return err
			}
		case effect.Audit != nil:
			c, err := tx.Copy(effect.Audit.Checkpoint.Claim.CopyID)
			if err != nil {
				return err
			}
			if s.verify == nil {
				return ErrUnsupported
			}
			if err := s.verify(ctx, c, effect.Audit.Checkpoint); err != nil {
				return err
			}
		case effect.PutCatalog != nil:
			if err := tx.PutWorkspaceCatalog(effect.PutCatalog.Catalog); err != nil {
				return err
			}
		case effect.PutCopy != nil:
			if err := tx.PutCopy(effect.PutCopy.Copy); err != nil {
				return err
			}
		case effect.PutListening != nil:
			for _, row := range effect.PutListening {
				if err := tx.PutListening(row); err != nil {
					return err
				}
			}
		case effect.Verify != nil:
			if s.verify == nil {
				if effect.Verify.Required {
					return ErrUnsupported
				}
			} else if err := s.verify(ctx, effect.Verify.Copy, effect.Verify.Checkpoint); err != nil {
				return err
			}
		case effect.Pin != nil:
			if err := tx.Pin(effect.Pin.State, effect.Pin.Copy, effect.Pin.Checkpoint); err != nil {
				return err
			}
		case effect.PinLive != nil:
			if err := tx.PinLive(effect.PinLive.State, effect.PinLive.Kind, effect.PinLive.BatchID, effect.PinLive.SHAs); err != nil {
				return err
			}
		case effect.AppendLive != nil:
			if err := tx.AppendLive(effect.AppendLive.LineageID, effect.AppendLive.Items); err != nil {
				return err
			}
		case effect.PutLiveHead != nil:
			if err := tx.PutLiveHead(effect.PutLiveHead.Head); err != nil {
				return err
			}
		case effect.PutLiveBatch != nil:
			receipt := effect.PutLiveBatch.Receipt
			receipt.Result = d.Result
			if err := tx.PutLiveBatch(effect.PutLiveBatch.LineageID, effect.PutLiveBatch.Kind, effect.PutLiveBatch.BatchID, receipt); err != nil {
				return err
			}
		case effect.PutState != nil:
			if err := tx.PutState(effect.PutState.State); err != nil {
				return err
			}
		case effect.ForkHistory != nil:
			if err := tx.ForkHistory(effect.ForkHistory.Source, effect.ForkHistory.Child, effect.ForkHistory.Head); err != nil {
				return err
			}
		}
	}
	*state = d.State
	return nil
}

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

func activate(state *State, q Request, now time.Time) (Result, error) {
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
		if state.HistoryHead != EmptyHead() && !localNativeCopy(*state, p.Runtime, p.CopyID) {
			// A start on the Runner that already owns the bound native copy can
			// resume it directly. Every other start needs a checkpoint covering
			// the current HistoryHead.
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
