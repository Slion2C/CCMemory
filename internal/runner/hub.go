package runner

import (
	"agentrepo/internal/live"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/platform/processjob"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"context"
	"errors"
	"fmt"

	"path/filepath"
)

// CopyInstanceID returns the physical-copy identity of one discovered session.
// A derived transcript is a rebuildable cache whose OS file identity changes on
// every native rewrite, so a materialized session uses its stable key instead.
func CopyInstanceID(item sessions.Session) (string, error) {
	if item.Derived {
		if item.Key == "" {
			return "", errors.New("derived session has no key")
		}
		return item.Key, nil
	}
	return fileidentity.ID(item.File)
}

func CandidateID(device string, item sessions.Session) (string, error) {
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		return "", err
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return "", err
	}
	instance, err := CopyInstanceID(item)
	if err != nil {
		return "", err
	}
	return PhysicalCopyID(device, home, instance, item.Key), nil
}
func (p *ProtocolRunner) Runtime() lineage.Runtime { return p.runtime }

// Receipt reports whether this Runner already consumed a start intent.
func (p *ProtocolRunner) Receipt(id string) (ProtocolReceipt, bool) {
	r, ok := p.receipts[id]
	return r, ok
}

// Fail records a preparation failure before a lease or process exists. Safe
// acquisition failures become not_started/failed; an ambiguous process leaves
// the Run stop_unknown and is never reported as stopped.
func (p *ProtocolRunner) Fail(ctx context.Context, lineageID string, run lineage.Run, cause error) error {
	f := lineage.StartFailure{Reason: "preparation_failed", ProcessState: "not_created", SessionAcquired: "never", Message: cause.Error()}
	var acquisition *AcquisitionError
	if errors.As(cause, &acquisition) {
		f = acquisition.Failure
		f.Message = cause.Error()
	}
	_, err := p.action(ctx, lineage.Request{Action: "run.fail", LineageID: lineageID, RunID: run.ID, Failure: &f, RequestID: digestID(run.ID, "run.fail", fmt.Sprint(run.PreparationAttempt))})
	return err
}
func (p *ProtocolRunner) Reserve(ctx context.Context, s lineage.State, c lineage.Copy, run string, recovery bool) error {
	q := lineage.Request{Action: "start.reserve", LineageID: s.ID, Copy: c, RunID: run, ReservationID: "start-" + run, ExpectedHead: s.HistoryHead, CheckpointID: s.RecoverableCheckpoint, RecoveryConfirmed: recovery}
	if s.Lease != nil {
		q.Claim = s.Lease.Claim
	}
	_, err := p.action(ctx, q)
	return err
}
func (p *ProtocolRunner) RegisterCopy(ctx context.Context, c lineage.Copy) error {
	_, err := p.action(ctx, lineage.Request{Action: "copy.register", LineageID: c.LineageID, Copy: c})
	return err
}

// ObserveItem always reads synchronously, even when NativeReadAsync is set. The
// managed start path reserves right after it, so the copy must be observed first.
func (p *ProtocolRunner) ObserveItem(ctx context.Context, item sessions.Session, s lineage.State, copies map[string]lineage.Copy) error {
	return p.observeMode(ctx, item, map[string]lineage.State{s.ID: s}, copies, false)
}

// SyncCopy performs a synchronous one-shot sync of item into lineage s,
// draining all bounded transcript windows with deferBodies=false so canonical
// history reaches the Hub without relying on background LiveSync. When
// wantLease is true, a temporary observed lease is acquired even if the local
// file is already at the Hub head (needed before checkpoint capture or local
// resume).
func (p *ProtocolRunner) SyncCopy(ctx context.Context, item sessions.Session, s *lineage.State, copies map[string]lineage.Copy, wantLease bool) error {
	states := map[string]lineage.State{s.ID: *s}
	cur, copy, err := p.ensureObservedCopy(ctx, item, states, copies)
	if err != nil {
		return err
	}
	if cur.DiscardedBranch() {
		*s = cur
		return nil
	}
	if cur.ConnectOnly() {
		if wantLease {
			if err := p.deferredMetadata(ctx, &cur, &copy); err != nil {
				return err
			}
		}
		*s = cur
		copies[copy.ID] = copy
		return nil
	}
	for {
		before := cur.HistoryHead
		scan, err := p.observeWindow(ctx, item, copy.ID, cur)
		if err != nil {
			return err
		}
		more := p.transcriptCache[copy.ID].more
		if err := p.uploadFromCommon(ctx, &cur, &copy, scan, scan.Base, false); err != nil {
			return err
		}
		if !more || cur.HistoryHead == before {
			break
		}
	}
	if wantLease && cur.Lease == nil {
		res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: cur.ID, Copy: copy, Base: cur.HistoryHead, LocalHead: cur.HistoryHead, WantLease: true})
		if err != nil {
			return err
		}
		cur = *res.State
		p.noteLeaseState(cur)
	}
	*s = cur
	copies[copy.ID] = copy
	return nil
}

// SyncProgress reports progress or failure for an active on-demand SyncRequest.
func (p *ProtocolRunner) SyncProgress(ctx context.Context, lineageID, requestID, stage, detail string) error {
	if len(detail) > 512 {
		detail = detail[:512]
	}
	_, err := p.action(ctx, lineage.Request{Action: "sync.progress", LineageID: lineageID, SyncRequestID: requestID, Stage: stage, Detail: detail})
	return err
}

// SyncComplete marks an active on-demand SyncRequest completed on the Hub.
func (p *ProtocolRunner) SyncComplete(ctx context.Context, lineageID, requestID string) error {
	_, err := p.action(ctx, lineage.Request{Action: "sync.complete", LineageID: lineageID, SyncRequestID: requestID})
	return err
}

// ReleaseObserver releases an observed lease held by this runtime on s.
func (p *ProtocolRunner) ReleaseObserver(ctx context.Context, s lineage.State) error {
	l := s.Lease
	if l == nil || l.Runtime != p.runtime || l.Mode != "observed" {
		return nil
	}
	_, err := p.action(ctx, lineage.Request{Action: "observer.release", LineageID: s.ID, Copy: lineage.Copy{ID: l.CopyID}, Claim: l.Claim})
	return err
}

func (p *ProtocolRunner) keepObservedLease(s lineage.State) bool {
	for _, r := range p.receipts {
		if r.LineageID == s.ID && r.PendingCheckpoint {
			return true
		}
	}
	if r := s.CheckpointRequest; r != nil && r.Stage != "FAILED" && (r.DeviceID == "" || r.DeviceID == p.device) {
		return true
	}
	if r := s.SyncRequest; r != nil && r.Stage != "FAILED" && (r.DeviceID == "" || r.DeviceID == p.device) {
		return true
	}
	if run := s.Runs[s.CurrentRun]; run.Origin == "hub" && run.State == "pending" && run.Runtime == p.runtime {
		return true
	}
	return false
}

func (p *ProtocolRunner) ReleaseUnselected(ctx context.Context, snap lineage.Snapshot) error {
	if p.Selection == nil {
		return nil
	}
	for _, s := range snap.States {
		l := s.Lease
		if l != nil && l.Runtime == p.runtime && l.Mode == "observed" {
			selected := p.Selection[l.CopyID] == s.ID
			for _, c := range snap.Copies {
				if c.ID == l.CopyID && p.Selection[PhysicalCopyID(c.DeviceID, c.HomeID, c.FileInstanceID, c.NativeKey)] == s.ID {
					selected = true
				}
			}
			next := s.Runs[s.CurrentRun]
			yielding := next.Origin == "hub" && next.State == "pending" && next.Runtime != p.runtime
			if (!selected && !p.keepObservedLease(s)) || yielding || p.ObservationPaused[s.ID] {
				if _, err := p.action(ctx, lineage.Request{Action: "observer.release", LineageID: s.ID, Copy: lineage.Copy{ID: l.CopyID}, Claim: l.Claim}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func (p *ProtocolRunner) Initialize(ctx context.Context, id, run, agent, home, cwd string, recovery bool) error {
	if _, ok := p.receipts[run]; ok {
		return nil
	}
	res, err := p.action(ctx, lineage.Request{Action: "init.reserve", RequestID: digestID(run, "init.reserve"), LineageID: id, RunID: run, RecoveryConfirmed: recovery})
	if err != nil {
		return err
	}
	r := ProtocolReceipt{LineageID: id, Run: res.State.Runs[run], Agent: agent, CWD: cwd, Copy: lineage.Copy{HomeID: home}, Phase: "starting"}
	if err = p.save(r); err != nil {
		return err
	}
	a, err := p.Acquire(ctx, sessions.RunView{ID: run, DeviceID: p.device, RuntimeID: p.runtime.ID, Agent: agent, Home: home, CWD: cwd})
	if err != nil {
		z := uint32(0)
		var acquisition *AcquisitionError
		safe := false
		if errors.As(err, &acquisition) {
			safe = acquisition.Failure.ProcessState == "not_created" || acquisition.Failure.ProcessState == "created_exited_tree_zero"
		}
		var noProcess *SafeStartError
		if errors.As(err, &noProcess) {
			safe = true
		}
		if safe {
			r.Evidence = &lineage.Evidence{ID: "stop-" + run, RunID: run, Supervisor: processjob.Supervisor(), InputClosed: true, ActiveProcesses: &z}
			r.Phase = "stopped"
			_ = p.save(r)
			return p.report(ctx, r)
		}
		return err
	}
	if a.Process == nil || a.Handle == "" {
		return fmt.Errorf("invalid initialization process")
	}
	p.processes[run] = a.Process
	r.CaptureProcess = a.Process
	r.Run.ProcessHandle = a.Handle
	r.Phase = "initializing"
	if err = p.save(r); err != nil {
		_ = p.stopLocal(ctx, run)
		return err
	}
	if p.Active != nil {
		return p.Active(ctx, p.token, r, a.Process)
	}
	return nil
}
func (p *ProtocolRunner) advanceInitial(ctx context.Context, r ProtocolReceipt) error {
	// A reservation lasts a minute, so the initializing heartbeat is renewed on
	// the same throttled schedule as a lease. Discovery still runs every pass.
	key := initRenewalKey(r.Run.ID)
	if p.renewalDue(key) {
		if _, err := p.action(ctx, lineage.Request{Action: "init.heartbeat", LineageID: r.LineageID, RunID: r.Run.ID}); err != nil {
			return err
		}
		p.noteRenewed(key)
	}
	item, found, err := p.DiscoverNew(ctx, r)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		return err
	}
	instance, err := CopyInstanceID(item)
	if err != nil {
		return err
	}
	c := lineage.Copy{ID: PhysicalCopyID(p.device, home, instance, item.Key), DeviceID: p.device, HomeID: home, FileInstanceID: instance, NativeKey: item.Key, LineageID: r.LineageID}
	if err = p.RegisterCopy(ctx, c); err != nil {
		return err
	}
	bound, err := p.action(ctx, lineage.Request{Action: "init.bind_copy", LineageID: r.LineageID, RunID: r.Run.ID, Copy: c})
	if err != nil {
		return err
	}
	r.Copy = c
	handle := r.Run.ProcessHandle
	r.Run = bound.State.Runs[r.Run.ID]
	r.Run.ProcessHandle = handle
	r.Phase = "bound"
	if err = p.save(r); err != nil {
		_ = p.stopLocal(ctx, r.Run.ID)
		return err
	}
	res, err := p.action(ctx, lineage.Request{Action: "lease.activate", LineageID: r.LineageID, RunID: r.Run.ID, ReservationID: r.Run.ID, Copy: c, SessionAcquired: "yes", ProcessHandle: r.Run.ProcessHandle})
	if err != nil {
		_ = p.stopLocal(ctx, r.Run.ID)
		return err
	}
	if p.OnActivated != nil {
		p.OnActivated(r.Run.ID)
	}
	r.Copy = c
	r.Run = res.State.Runs[r.Run.ID]
	r.Claim = res.State.Lease.Claim
	p.noteLeaseState(*res.State)
	r.Phase = "running"
	if err = p.save(r); err != nil {
		return err
	}
	if p.Selection != nil {
		p.Selection[c.ID] = r.LineageID
	}
	if p.Active != nil {
		return p.Active(ctx, p.token, r, p.processes[r.Run.ID])
	}
	return nil
}

// CanResumeLocal checks the target before observation is allowed to mutate a
// lineage. A stale or divergent local copy must be preserved and restored aside.
func (p *ProtocolRunner) CanResumeLocal(ctx context.Context, item sessions.Session, c lineage.Copy, s lineage.State) (bool, error) {
	// The window starts exactly at the Hub head. A native file that does not
	// reproduce that head is a conflict: the copy is not current.
	var win livesync.NativeWindow
	var err error
	if p.NativeReadAsync {
		// A pending proof is not a mismatch. Returning false here would restore the
		// local copy aside, so the caller must retry instead.
		res, ready, pollErr := p.asyncResult(item, observationOpResume, c.ID, s)
		if pollErr != nil {
			return false, pollErr
		}
		if !ready {
			return false, ErrObservationPending
		}
		win = livesync.NativeWindow{Transcript: res.scan, More: res.more}
		err = res.err
	} else {
		win, err = p.readObservedWindow(ctx, item, c.ID, s.HistoryHead)
	}
	if errors.Is(err, lineage.ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(win.Transcript.Lines) == 0 && !win.More {
		// An empty window at a non-empty Hub head is only a valid local resume when
		// the native file actually reaches that head. A shorter local copy (for
		// example a fresh handoff target that has not restored yet) must not be
		// treated as current merely because the window contains no lines.
		if s.HistoryHead.Records > 0 && win.ObservedSize < s.HistoryHead.Offset {
			return false, nil
		}
		return true, nil
	}
	return s.Lease == nil || (s.Lease.Runtime == p.runtime && s.Lease.CopyID == c.ID), nil
}
