package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

type ProtocolTransport interface {
	ProtocolAction(context.Context, string, lineage.Request) (lineage.Result, error)
	ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error)
	ProtocolHistory(context.Context, string, string, int64) (lineage.HistoryPage, error)
}

// AcquiredProcess is a process accepted by the configured acquisition policy.
// A temporary worker-readiness policy marks its handle with assumed-native-.
type AcquiredProcess struct {
	Process ManagedProcess
	Handle  string
}
type AcquisitionError struct {
	Failure lineage.StartFailure
	Err     error
}

func (e *AcquisitionError) Error() string { return e.Err.Error() }
func (e *AcquisitionError) Unwrap() error { return e.Err }

type ProtocolReceipt struct {
	LineageID  string                `json:"lineageId"`
	Run        lineage.Run           `json:"run"`
	Copy       lineage.Copy          `json:"copy"`
	Claim      lineage.Claim         `json:"claim"`
	Phase      string                `json:"phase"`
	Evidence   *lineage.Evidence     `json:"evidence,omitempty"`
	Failure    *lineage.StartFailure `json:"failure,omitempty"`
	Checkpoint *lineage.Checkpoint   `json:"checkpoint,omitempty"`
}

// ProtocolRunner owns runtime registration, physical-copy observation and the
// primitive lease lifecycle. Workflow sequencing belongs to its caller.
type ProtocolRunner struct {
	Dir        string
	Transport  ProtocolTransport
	Source     WorkspaceSource
	Adapters   map[string]sessions.TranscriptAdapter
	Acquire    func(context.Context, sessions.RunView) (AcquiredProcess, error)
	BeforeStop func(context.Context, string, ProtocolReceipt) error
	Active     func(context.Context, string, ProtocolReceipt, ManagedProcess) error
	// Capture freezes native objects locally; Publish performs network IO later.
	CapturedHistory          func(context.Context, ProtocolReceipt) (lineage.Transcript, error)
	Capture                  func(context.Context, ProtocolReceipt) (lineage.Checkpoint, error)
	Publish                  func(context.Context, string, ProtocolReceipt) error
	runtime                  lineage.Runtime
	device, runtimeID, token string
	processes                map[string]ManagedProcess
	receipts                 map[string]ProtocolReceipt
	homeLocks                map[string]func()
}

func protocolID() string { var b [16]byte; _, _ = rand.Read(b[:]); return hex.EncodeToString(b[:]) }

// PhysicalCopyID names a canonical home and OS file instance, not a native UUID alone.
func PhysicalCopyID(device, home, instance, native string) string {
	return digestID(device, home, instance, native)
}

func digestID(parts ...string) string {
	raw, _ := json.Marshal(parts)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
func (p *ProtocolRunner) Bind(device, runtime string) error {
	p.device, p.runtimeID = device, runtime
	p.processes = map[string]ManagedProcess{}
	p.receipts = map[string]ProtocolReceipt{}
	p.homeLocks = map[string]func(){}
	paths, err := filepath.Glob(filepath.Join(p.Dir, "runner", "protocol-runs", "*.json"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var r ProtocolReceipt
		if err = json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if r.Run.ID == "" || r.Run.Runtime.DeviceID != device {
			return fmt.Errorf("invalid protocol receipt")
		}
		p.receipts[r.Run.ID] = r
	}
	return nil
}
func (p *ProtocolRunner) save(r ProtocolReceipt) error {
	path := filepath.Join(p.Dir, "runner", "protocol-runs", digestID(r.Run.ID)+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = atomicfile.Write(path, raw); err == nil {
		p.receipts[r.Run.ID] = r
	}
	return err
}
func (p *ProtocolRunner) action(ctx context.Context, q lineage.Request) (lineage.Result, error) {
	q.Version = lineage.Version
	if q.RequestID == "" {
		q.RequestID = protocolID()
	}
	if q.Runtime.ID == "" {
		q.Runtime = p.runtime
	}
	return p.Transport.ProtocolAction(ctx, p.token, q)
}
func (p *ProtocolRunner) register(ctx context.Context, snap lineage.Snapshot) error {
	if snap.Runtime.ID == p.runtimeID {
		p.runtime = snap.Runtime
		return nil
	}
	if snap.Runtime.ID != "" {
		var previous lineage.Runtime
		raw, err := os.ReadFile(filepath.Join(p.Dir, "runner", "stopped-runtime.json"))
		if err != nil || json.Unmarshal(raw, &previous) != nil || previous != snap.Runtime {
			return fmt.Errorf("previous runtime has no local shutdown proof: %w", lineage.ErrFenced)
		}
		// A prior process may have durable stop evidence. Replay it before
		// releasing its runtime; an ambiguous start remains fenced for review.
		for _, r := range p.receipts {
			if r.Run.Runtime == snap.Runtime && (r.Evidence != nil || r.Failure != nil) {
				if err := p.report(ctx, r); err != nil {
					return err
				}
			}
		}
		if _, err := p.action(ctx, lineage.Request{Action: "runtime.release", Runtime: snap.Runtime}); err != nil {
			return fmt.Errorf("previous runtime requires stop evidence or explicit replacement: %w", err)
		}
	}
	rt := lineage.Runtime{DeviceID: p.device, ID: p.runtimeID, Generation: snap.Runtime.Generation, MachineID: p.device}
	res, err := p.action(ctx, lineage.Request{Action: "runtime.register", Runtime: rt})
	if err != nil {
		return err
	}
	p.runtime = *res.Runtime
	return nil
}

func (p *ProtocolRunner) Step(ctx context.Context, token string) error {
	p.token = token
	snap, err := p.Transport.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	if p.runtime.Generation == 0 {
		if err = p.register(ctx, snap); err != nil {
			return err
		}
		snap, err = p.Transport.ProtocolSnapshot(ctx, token)
		if err != nil {
			return err
		}
	}
	if snap.Runtime != p.runtime {
		for id := range p.processes {
			if err := p.stopLocal(ctx, id); err != nil {
				return err
			}
		}
		return lineage.ErrFenced
	}
	states := map[string]lineage.State{}
	copies := map[string]lineage.Copy{}
	for _, s := range snap.States {
		states[s.ID] = s
	}
	for _, c := range snap.Copies {
		copies[c.ID] = c
	}
	for id, r := range p.receipts {
		if r.Phase == "acknowledged" && p.processes[id] == nil {
			continue
		}
		s := states[r.LineageID]
		run := s.Runs[id]
		if run.Evidence != nil {
			if r.Phase != "acknowledged" {
				r.Phase = "acknowledged"
				if err = p.save(r); err != nil {
					return err
				}
			}
			continue
		}
		if p.processes[id] != nil && (s.Lease == nil || s.Lease.Claim != r.Claim || run.State == "stopping" || run.State == "stop_unknown") {
			if run.State == "stopping" && s.Lease != nil && s.Lease.Claim == r.Claim && p.BeforeStop != nil {
				if err = p.BeforeStop(ctx, token, r); err != nil {
					return err
				}
			}
			if err = p.stopLocal(ctx, id); err != nil {
				return err
			}
			r = p.receipts[id]
		}
		if r.Evidence != nil || r.Failure != nil {
			if err = p.report(ctx, r); err != nil {
				return err
			}
		}
	}
	snap, err = p.Transport.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	states = map[string]lineage.State{}
	for _, s := range snap.States {
		states[s.ID] = s
	}
	items, _, err := p.Source.Snapshot(ctx, p.device)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.File == "" || item.RepoKey == "" || p.Adapters[item.Agent] == nil {
			continue
		}
		if err = p.observe(ctx, item, states, copies); err != nil {
			return fmt.Errorf("observe %s: %w", item.Key, err)
		}
	}
	// Re-read after uploads. Reservation expectations are checked at commit;
	// no stale snapshot can manufacture an acquired lease.
	snap, err = p.Transport.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	for _, s := range snap.States {
		if run := s.Runs[s.CurrentRun]; run.State == "pending" && run.Runtime == p.runtime && s.Reservation == nil && s.Lease != nil && s.Lease.Mode == "observed" && s.Lease.Runtime == p.runtime && s.Lease.CopyID == run.CopyID {
			res, err := p.action(ctx, lineage.Request{Action: "start.reserve", LineageID: s.ID, Copy: lineage.Copy{ID: run.CopyID}, RunID: run.ID, ReservationID: "start-" + run.ID, ExpectedHead: s.HistoryHead, Claim: s.Lease.Claim})
			if err != nil {
				return err
			}
			s = *res.State
		}
		if reserve := s.Reservation; reserve != nil && reserve.Runtime == p.runtime {
			for _, c := range snap.Copies {
				if c.ID == reserve.CopyID {
					if err = p.start(ctx, s, c); err != nil {
						return err
					}
					break
				}
			}
		}
	}
	if p.Active != nil {
		for id, process := range p.processes {
			r := p.receipts[id]
			if r.Phase == "running" {
				if err = p.Active(ctx, token, r, process); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (p *ProtocolRunner) observe(ctx context.Context, item sessions.Session, states map[string]lineage.State, copies map[string]lineage.Copy) error {
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		return err
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return err
	}
	if p.homeLocks[home] == nil {
		lock, err := datalock.Acquire(filepath.Join(home, ".agentrepo-runner"))
		if err != nil {
			return err
		}
		p.homeLocks[home] = func() { _ = lock.Unlock(); _ = lock.Close() }
	}
	instance, err := fileidentity.ID(item.File)
	if err != nil {
		return err
	}
	var copy lineage.Copy
	for _, c := range copies {
		if c.DeviceID == p.device && c.NativeKey == item.Key && c.LineageID != "" && ((c.HomeID == home && c.FileInstanceID == instance) || (c.HomeID == "" && c.FileInstanceID == "")) {
			copy = c
			if c.HomeID != "" {
				break
			}
		}
	}
	if copy.ID == "" {
		copy = lineage.Copy{ID: PhysicalCopyID(p.device, home, instance, item.Key), DeviceID: p.device, NativeKey: item.Key, LineageID: "platform-" + item.Agent + "-" + item.ID}
	}
	s, exists := states[copy.LineageID]
	if !exists {
		res, err := p.action(ctx, lineage.Request{Action: "lineage.create", LineageID: copy.LineageID, RepoKey: item.RepoKey})
		if err != nil {
			return err
		}
		s = *res.State
	}
	if copy.HomeID == "" || copies[copy.ID].ID == "" {
		copy.HomeID, copy.FileInstanceID = home, instance
		if _, err = p.action(ctx, lineage.Request{Action: "copy.register", LineageID: s.ID, Copy: copy}); err != nil {
			return err
		}
		copies[copy.ID] = copy
	}
	f, err := os.Open(item.File)
	if err != nil {
		return err
	}
	scan, err := lineage.ReadTranscript(ctx, f, p.Adapters[item.Agent])
	f.Close()
	if err != nil {
		return err
	}
	if err = p.upload(ctx, &s, &copy, scan); err != nil {
		return err
	}
	states[s.ID] = s
	copies[copy.ID] = copy
	return nil
}

func (p *ProtocolRunner) upload(ctx context.Context, s *lineage.State, c *lineage.Copy, scan lineage.Transcript) error {
	local := scan.Heads[len(scan.Heads)-1]
	// Find a common record boundary, never compare native offsets to hashes.
	base := lineage.EmptyHead()
	if s.HistoryHead.Records < int64(len(scan.Heads)) && scan.Heads[s.HistoryHead.Records] == s.HistoryHead {
		base = s.HistoryHead
	} else {
		for base.Records < s.HistoryHead.Records && base.Records < local.Records {
			page, err := p.Transport.ProtocolHistory(ctx, p.token, s.ID, base.Records)
			if err != nil {
				return err
			}
			if page.From != base || len(page.Lines) == 0 {
				return lineage.ErrConflict
			}
			diverged := false
			for _, line := range page.Lines {
				next, err := lineage.Advance(base, []string{line})
				if err != nil {
					return err
				}
				if next.Records >= int64(len(scan.Heads)) || scan.Heads[next.Records] != next {
					diverged = true
					break
				}
				base = next
			}
			if diverged {
				break
			}
		}
	}
	if run := s.Runs[s.CurrentRun]; run.State == "pending" && run.Runtime == p.runtime && run.CopyID == c.ID && base != s.HistoryHead {
		return lineage.ErrCheckpointLag
	}
	if local == base && s.Lease == nil {
		// A failed managed start retains explicit execution intent. Refresh
		// its observation after restart so the user can retry that same copy.
		for _, run := range s.Runs {
			if run.CopyID == c.ID && run.Runtime.DeviceID == p.device && (run.State == "not_started" || run.State == "failed" || (run.State == "pending" && run.ID == s.CurrentRun && run.Runtime == p.runtime && local == s.HistoryHead)) {
				res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: base, LocalHead: local, WantLease: true})
				if err != nil {
					return err
				}
				*s = *res.State
				break
			}
		}
		return nil
	}
	if base != s.HistoryHead || (s.Lease != nil && (s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID)) {
		if local == base {
			return nil
		}
		// A live lease on this physical copy cannot be forked underneath its
		// process. Stop/reconcile first; external writers stay untouched.
		res, err := p.action(ctx, lineage.Request{Action: "fork.create", LineageID: s.ID, Copy: *c, Base: base, ForkID: "fork-" + protocolID(), ForkCopyID: protocolID()})
		if err != nil {
			return err
		}
		*s, *c = *res.State, *res.Copy
	}
	for s.HistoryHead.Records < local.Records || (s.Lease != nil && s.Lease.Runtime == p.runtime && s.Lease.CopyID == c.ID) {
		start := s.HistoryHead.Records
		end := start
		size := 0
		for end < local.Records && end-start < 256 && size+len(scan.Lines[end]) <= 512*1024 {
			size += len(scan.Lines[end])
			end++
		}
		if end == start && start < local.Records {
			return fmt.Errorf("protocol record exceeds batch limit")
		}
		if s.Lease == nil {
			res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: s.HistoryHead, LocalHead: scan.Heads[end], Lines: scan.Lines[start:end], WantLease: end > start})
			if err != nil {
				return err
			}
			*s = *res.State
			if res.Authority != "claim" {
				return nil
			}
		}
		if s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID {
			return lineage.ErrFenced
		}
		q := lineage.Request{Action: "observer.heartbeat", LineageID: s.ID, Copy: *c, Claim: s.Lease.Claim}
		if end > start {
			q.Action = "history.batch"
			q.ExpectedHead = s.HistoryHead
			q.ResultingHead = scan.Heads[end]
			q.Lines = scan.Lines[start:end]
			q.BatchID = digestID(q.Claim.LeaseID, q.ExpectedHead.Hash, q.ResultingHead.Hash)
		}
		res, err := p.action(ctx, q)
		if err != nil {
			return err
		}
		*s = *res.State
		if s.HistoryHead == local {
			return nil
		}
	}
	return nil
}

func (p *ProtocolRunner) start(ctx context.Context, s lineage.State, c lineage.Copy) error {
	r := s.Runs[s.Reservation.RunID]
	if _, exists := p.receipts[r.ID]; exists {
		return nil
	} // consumed before launch, including crashes
	receipt := ProtocolReceipt{LineageID: s.ID, Run: r, Copy: c, Phase: "starting"}
	if err := p.save(receipt); err != nil {
		return err
	}
	var acquired AcquiredProcess
	var err error
	if p.Acquire == nil {
		err = &AcquisitionError{Failure: lineage.StartFailure{Reason: "version_incompatible", ProcessState: "not_created", SessionAcquired: "never"}, Err: fmt.Errorf("native session acquisition adapter unavailable")}
	} else {
		acquired, err = p.Acquire(ctx, sessions.RunView{ID: r.ID, DeviceID: p.device, RuntimeID: p.runtime.ID, NativeKey: c.NativeKey, CopyID: c.ID, Home: c.HomeID, State: r.State})
	}
	if err != nil {
		failure := lineage.StartFailure{Reason: "unknown", ProcessState: "created_alive_or_unknown", SessionAcquired: "unknown"}
		var known *AcquisitionError
		if errors.As(err, &known) {
			failure = known.Failure
		}
		receipt.Failure = &failure
		receipt.Phase = "failed"
		if saveErr := p.save(receipt); saveErr != nil {
			return saveErr
		}
		log.Printf("Runner 启动未获原生会话确认：%v", err)
		return p.report(ctx, receipt)
	}
	if acquired.Process == nil || acquired.Handle == "" {
		if acquired.Process != nil {
			_ = stopManaged(ctx, acquired.Process)
			_ = acquired.Process.Close()
		}
		return fmt.Errorf("invalid acquisition proof")
	}
	p.processes[r.ID] = acquired.Process
	q := lineage.Request{Action: "lease.activate", LineageID: s.ID, Copy: c, RunID: r.ID, ReservationID: s.Reservation.ID, SessionAcquired: "yes", ProcessHandle: acquired.Handle}
	if s.Reservation.Observed != nil {
		q.Action = "lease.upgrade"
		q.Claim = *s.Reservation.Observed
	}
	res, err := p.action(ctx, q)
	if err != nil {
		// An ACK can be lost after activation. Stop first, then use the next
		// snapshot to reconcile the epoch; never leave an unconfirmed process.
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if stopErr := p.stopLocal(stopCtx, r.ID); stopErr != nil {
			return errors.Join(err, stopErr)
		}
		return err
	}
	receipt.Run = res.State.Runs[r.ID]
	receipt.Claim = res.State.Lease.Claim
	receipt.Phase = "running"
	if err = p.save(receipt); err != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = p.stopLocal(stopCtx, r.ID)
		return err
	}
	return nil
}

func (p *ProtocolRunner) stopLocal(ctx context.Context, id string) error {
	process := p.processes[id]
	if process == nil {
		return nil
	}
	if err := stopManaged(ctx, process); err != nil {
		return err
	}
	r := p.receipts[id]
	zero := uint32(0)
	r.Evidence = &lineage.Evidence{ID: "stop-" + id, RunID: id, EpochAtStop: r.Run.Epoch, Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &zero, FinalHistory: lineage.EmptyHead()}
	r.Phase = "stopped"
	// Persist the process fact before attempting any export or network call.
	if err := p.save(r); err != nil {
		return err
	}
	_ = process.Close()
	delete(p.processes, id)
	if p.Capture != nil {
		cp, err := p.Capture(ctx, r)
		if err != nil {
			return err
		}
		r.Checkpoint = &cp
		r.Evidence.FinalHistory = cp.CoversThrough
		if err = p.save(r); err != nil {
			return err
		}
	}
	return nil
}
func (p *ProtocolRunner) report(ctx context.Context, r ProtocolReceipt) error {
	q := lineage.Request{Runtime: r.Run.Runtime, LineageID: r.LineageID, Copy: r.Copy, RunID: r.Run.ID, Claim: r.Claim}
	if r.Evidence != nil {
		snap, err := p.Transport.ProtocolSnapshot(ctx, p.token)
		if err != nil {
			return err
		}
		var state lineage.State
		for _, s := range snap.States {
			if s.ID == r.LineageID {
				state = s
				break
			}
		}
		run := state.Runs[r.Run.ID]
		if run.Evidence != nil {
			r.Phase = "acknowledged"
			return p.save(r)
		}
		if run.ID == "" {
			return lineage.ErrMissing
		}
		// Reconcile a lost activation response without weakening epoch checks.
		r.Run = run
		r.Evidence.EpochAtStop = run.Epoch
		if state.Lease != nil && state.Lease.RunID == run.ID {
			r.Claim = state.Lease.Claim
			q.Claim = r.Claim
			r.Evidence.FinalHistory = state.HistoryHead
		}
		if r.Checkpoint != nil && p.Publish != nil && snap.Runtime == run.Runtime && r.Claim.Epoch > 0 {
			if state.Lease != nil && state.Lease.RunID == run.ID && p.CapturedHistory != nil {
				scan, err := p.CapturedHistory(ctx, r)
				if err != nil {
					return err
				}
				if state.HistoryHead.Records >= int64(len(scan.Heads)) || scan.Heads[state.HistoryHead.Records] != state.HistoryHead {
					return lineage.ErrCheckpointLag
				}
				copy := r.Copy
				if err = p.upload(ctx, &state, &copy, scan); err != nil {
					return err
				}
				r.Evidence.FinalHistory = state.HistoryHead
			}
			cp := *r.Checkpoint
			cp.Claim = r.Claim
			if err = p.Publish(ctx, p.token, r); err != nil {
				return err
			}
			if _, exists := state.Checkpoints[cp.ID]; !exists {
				cq := q
				cq.Action = "checkpoint.put"
				cq.Checkpoint = &cp
				if _, err = p.action(ctx, cq); err != nil {
					return err
				}
			}
			r.Evidence.CheckpointID = cp.ID
		}
		if err = p.save(r); err != nil {
			return err
		}
		q.Action = "stop.evidence"
		if snap.Runtime != run.Runtime {
			q.Action = "archive.stale"
		}
		q.Evidence = r.Evidence
	} else if r.Failure != nil {
		q.Action = "start_failed"
		q.Failure = r.Failure
	} else {
		return nil
	}
	q.RequestID = digestID(r.Run.ID, q.Action)
	_, err := p.action(ctx, q)
	if err == nil {
		r.Phase = "acknowledged"
		err = p.save(r)
	}
	return err
}

// Close uses a fresh context: cancellation of the control connection must not
// cancel local stop verification or durable receipt creation.
func (p *ProtocolRunner) Close() error {
	defer func() {
		for _, release := range p.homeLocks {
			release()
		}
		p.homeLocks = map[string]func(){}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var failures []error
	for id := range p.processes {
		if err := p.stopLocal(ctx, id); err != nil {
			failures = append(failures, err)
		}
	}
	clean := len(p.processes) == 0
	for _, r := range p.receipts {
		if r.Run.Runtime != p.runtime || r.Evidence != nil {
			continue
		}
		if r.Failure == nil || (r.Failure.ProcessState != "not_created" && r.Failure.ProcessState != "created_exited_tree_zero") {
			clean = false
		}
	}
	if clean && p.runtime.Generation > 0 {
		raw, _ := json.Marshal(p.runtime)
		path := filepath.Join(p.Dir, "runner", "stopped-runtime.json")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			failures = append(failures, err)
		} else if err = atomicfile.Write(path, raw); err != nil {
			failures = append(failures, err)
		}
	}

	for _, r := range p.receipts {
		if r.Evidence != nil && r.Phase != "acknowledged" {
			if err := p.report(ctx, r); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if p.runtime.Generation > 0 {
		_, err := p.action(ctx, lineage.Request{Action: "runtime.release"})
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
