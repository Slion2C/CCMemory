package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/processjob"
	"agentrepo/internal/sessions"
)

type ExecutionTransport interface {
	Executions(context.Context, string) ([]sessions.ExecutionView, error)
	UpdateExecution(context.Context, string, string, sessions.ExecutionRequest) (sessions.ExecutionView, error)
}

// ManagedProcess closes ALL input before terminating and verifying its OS job.
// Stop must return only after the entire managed job has zero active processes.
type ManagedProcess interface {
	Pause(context.Context) error
	Stop(context.Context) error
	Close() error
}

// SafeStartError may only be returned after proving no process was started or
// the complete supervised tree has exited. Ordinary errors remain unknown.
type SafeStartError struct {
	Err        error
	NotCreated bool
}

func (e *SafeStartError) Error() string { return e.Err.Error() }
func (e *SafeStartError) Unwrap() error { return e.Err }

type runReceipt struct {
	Failure        string                   `json:"failure,omitempty"`
	FailureStopped bool                     `json:"failureStopped,omitempty"`
	Claim          sessions.RunClaim        `json:"claim"`
	NativeKey      string                   `json:"nativeKey"`
	Phase          string                   `json:"phase"`
	Evidence       *sessions.StopBundleView `json:"evidence,omitempty"`
}

// Executor retains a durable start receipt before creating any process. An
// ambiguous receipt after a crash is never retried as a fresh process launch.
type Executor struct {
	mu                  sync.Mutex
	claimMu             sync.RWMutex
	Dir                 string
	Transport           ExecutionTransport
	Start               func(context.Context, sessions.RunView) (ManagedProcess, error)
	Snapshot            func(context.Context, string, sessions.RunView) (string, error)
	PrepareTransfer     func(context.Context, string, sessions.ExecutionView) (sessions.TransferReport, error)
	BeforeStop          func(context.Context, sessions.ExecutionView) error
	DeliverInput        func(context.Context, ManagedProcess, string, string) error
	Stream              func(context.Context, string, sessions.RunClaim, ManagedProcess) error
	streams             map[string]*streamRelay
	streamWG            sync.WaitGroup
	deviceID, runtimeID string
	processes           map[string]ManagedProcess
	receipts            map[string]runReceipt
	claims              map[string]*sessions.RunClaim
}

func (x *Executor) Bind(device, runtime string) {
	x.deviceID = device
	x.runtimeID = runtime
	x.processes = map[string]ManagedProcess{}
	x.receipts = map[string]runReceipt{}
	x.claims = map[string]*sessions.RunClaim{}
	x.streams = map[string]*streamRelay{}
}

// streamRelay is one terminal relay goroutine. Its identity lets the goroutine
// remove exactly its own registration after a later ResetStream or stop replaced
// it; a context.CancelFunc cannot be compared, and the map would leak one dead
// entry per stopped run for the life of the Runner.
type streamRelay struct{ cancel context.CancelFunc }

// startStreamLocked registers and starts the terminal relay for one run. The
// caller holds x.mu. The goroutine unregisters itself when it returns, so a
// relay that a transient error ended does not block a later restart.
func (x *Executor) startStreamLocked(id string, parent context.Context, token string, claim sessions.RunClaim, p ManagedProcess) {
	if x.Stream == nil || x.streams[id] != nil {
		return
	}
	streamCtx, cancel := context.WithCancel(parent)
	relay := &streamRelay{cancel: cancel}
	x.streams[id] = relay
	x.streamWG.Add(1)
	go func() {
		defer x.streamWG.Done()
		defer x.dropStream(id, relay)
		_ = x.Stream(streamCtx, token, claim, p)
	}()
}

// dropStream removes a relay registration only when it is still the one this
// goroutine created.
func (x *Executor) dropStream(id string, relay *streamRelay) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.streams[id] == relay {
		delete(x.streams, id)
	}
}

// stopLocal unregisters and cancels the terminal relay of a run whose managed
// process is being stopped, reaped or fenced. The caller holds x.mu. Without it
// a stopped run keeps its relay context and map entry until shutdown, and a
// later rebind cannot prove that the previous terminal is gone.
func (x *Executor) stopLocal(id string) {
	if relay := x.streams[id]; relay != nil {
		relay.cancel()
		delete(x.streams, id)
	}
}

func (x *Executor) receiptPath(id string) string {
	h := sha256.Sum256([]byte(id))
	return filepath.Join(x.Dir, "runner", "runs", hex.EncodeToString(h[:])+".json")
}
func (x *Executor) save(r runReceipt) error {
	path := x.receiptPath(r.Claim.RunID)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = atomicfile.Write(path, body); err != nil {
		return err
	}
	x.receipts[r.Claim.RunID] = r
	return nil
}

func (x *Executor) Claim(native string) (*sessions.RunClaim, bool) {
	x.claimMu.RLock()
	defer x.claimMu.RUnlock()
	c, ok := x.claims[native]
	return c, ok
}

func (x *Executor) Step(ctx context.Context, token string, flush func(context.Context, string) (sessions.HistoryCursor, error)) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	all, err := x.Transport.Executions(ctx, token)
	if err != nil {
		return err
	}
	claims := map[string]*sessions.RunClaim{}
	for _, e := range all {
		for _, r := range e.Runs {
			if r.DeviceID == x.deviceID {
				claims[r.NativeKey] = nil
			}
		}
		for _, h := range e.Handoffs {
			if h.Target.DeviceID == x.deviceID {
				claims[h.Target.NativeKey] = nil
			}
		}
		r := e.Runs[e.CurrentRun]
		if r.DeviceID == x.deviceID && r.RuntimeID == x.runtimeID && r.State != sessions.RunStopped {
			c := r.Claim(e.Key)
			claims[r.NativeKey] = &c
		}
	}
	x.claimMu.Lock()
	x.claims = claims
	x.claimMu.Unlock()
	for _, e := range all {
		if t := e.Transfer; t != nil && x.PrepareTransfer != nil {
			actor := t.Target
			if t.Phase == "source" {
				actor = t.Source
			}
			if actor.DeviceID == x.deviceID && actor.RuntimeID == x.runtimeID && (t.Phase == "source" || t.Phase == "target" || t.Phase == "importing") {
				report, prepErr := x.PrepareTransfer(ctx, token, e)
				report.Attempt = t.Attempt
				report.Phase = t.Phase
				if prepErr != nil {
					report.Error = prepErr.Error()
				}
				if _, err = x.Transport.UpdateExecution(ctx, token, e.Key, sessions.ExecutionRequest{Action: "transfer_report", Claim: actor.Claim(e.Key), Report: &report}); err != nil {
					return err
				}
				continue
			}
		}
		r := e.Runs[e.CurrentRun]
		// A stale local process is stopped even if the current owner is another device.
		for id, p := range x.processes {
			receipt := x.receipts[id]
			if receipt.Claim.SessionKey == e.Key && receipt.Claim != r.Claim(e.Key) {
				if err := stopManaged(ctx, p); err != nil {
					return err
				}
				p.Close()
				delete(x.processes, id)
				x.stopLocal(id)
			}
		}
		if r.DeviceID != x.deviceID || r.RuntimeID != x.runtimeID {
			continue
		}
		if receipt, ok := x.receipts[r.ID]; ok && receipt.Phase == "failed" && (r.State == sessions.RunStarting || r.State == sessions.RunUnknown) {
			if err = x.reportStartFailure(ctx, token, e.Key, receipt); err != nil {
				return err
			}
			continue
		}
		switch r.State {
		case sessions.RunRunning:
			if x.DeliverInput != nil && (e.Transfer == nil || e.Transfer.Phase == "complete") {
				for _, i := range e.Inputs {
					if i.State == "delivered" {
						continue
					}
					p := x.processes[r.ID]
					if p == nil {
						break
					}
					q := sessions.ExecutionRequest{Action: "reserve_input", Claim: r.Claim(e.Key), InputID: i.ID}
					if _, err = x.Transport.UpdateExecution(ctx, token, e.Key, q); err != nil {
						return err
					}
					if err = x.DeliverInput(ctx, p, i.ID, i.Text); err != nil {
						return err
					}
					q.Action = "ack_input"
					if _, err = x.Transport.UpdateExecution(ctx, token, e.Key, q); err != nil {
						return err
					}
				}
			}
		case sessions.RunStarting:
			if err = x.start(ctx, token, e, r); err != nil {
				return err
			}
		case sessions.RunStopping, sessions.RunUnknown:
			if e.ActiveHandoff != "" {
				if err = x.stop(ctx, token, e, r, flush); err != nil {
					return err
				}
			} else if p := x.processes[r.ID]; p != nil {
				if err = stopManaged(ctx, p); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (x *Executor) start(ctx context.Context, token string, e sessions.ExecutionView, r sessions.RunView) error {
	claim := r.Claim(e.Key)
	receipt, exists := x.receipts[r.ID]
	if !exists {
		data, err := os.ReadFile(x.receiptPath(r.ID))
		if err == nil {
			if err = json.Unmarshal(data, &receipt); err != nil {
				return err
			}
			x.receipts[r.ID] = receipt
			exists = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if exists && (receipt.Claim != claim || receipt.Phase != "running" || x.processes[r.ID] == nil) {
		if receipt.Claim == claim && receipt.Phase == "failed" {
			return x.reportStartFailure(ctx, token, e.Key, receipt)
		}
		return fmt.Errorf("%w：run_id 已消费，停止状态未知", sessions.ErrExecutionConflict)
	}
	if !exists {
		// Revalidate the command immediately before consuming its start permit.
		if _, err := x.Transport.UpdateExecution(ctx, token, e.Key, sessions.ExecutionRequest{Action: "permit", Claim: claim}); err != nil {
			return err
		}
		receipt = runReceipt{Claim: claim, NativeKey: r.NativeKey, Phase: "starting"}
		if err := x.save(receipt); err != nil {
			return err
		}
		p, err := x.Start(ctx, r)
		if err != nil {
			if e.Transfer != nil && e.Transfer.Target.ID == r.ID {
				var safe *SafeStartError
				receipt.Phase = "failed"
				receipt.Failure = err.Error()
				receipt.FailureStopped = errors.As(err, &safe)
				if saveErr := x.save(receipt); saveErr != nil {
					return errors.Join(err, saveErr)
				}
				return x.reportStartFailure(ctx, token, e.Key, receipt)
			}
			return err
		}
		x.processes[r.ID] = p
		receipt.Phase = "running"
		if err = x.save(receipt); err != nil {
			p.Close()
			return err
		}
	}
	_, err := x.Transport.UpdateExecution(ctx, token, e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim})
	if errors.Is(err, sessions.ErrExecutionFenced) {
		return errors.Join(err, x.fenceLocked(ctx, r.NativeKey))
	}
	if err == nil {
		// The process is running; publish the durable receipt before the
		// terminal relay starts.
		x.startStreamLocked(r.ID, ctx, token, claim, x.processes[r.ID])
	}
	return err
}

func (x *Executor) reportStartFailure(ctx context.Context, token, key string, receipt runReceipt) error {
	_, err := x.Transport.UpdateExecution(ctx, token, key, sessions.ExecutionRequest{Action: "start_failed", Claim: receipt.Claim, FailureStopped: receipt.FailureStopped, Report: &sessions.TransferReport{Error: receipt.Failure}})
	return err
}

func (x *Executor) stop(ctx context.Context, token string, e sessions.ExecutionView, r sessions.RunView, flush func(context.Context, string) (sessions.HistoryCursor, error)) error {
	receipt, ok := x.receipts[r.ID]
	if !ok {
		return sessions.ErrExecutionConflict
	}
	if receipt.Evidence == nil {
		p := x.processes[r.ID]
		if p == nil {
			return sessions.ErrExecutionConflict
		}
		if receipt.Phase == "running" && e.Transfer != nil && x.BeforeStop != nil {
			if err := x.BeforeStop(ctx, e); err != nil {
				_, reportErr := x.Transport.UpdateExecution(ctx, token, e.Key, sessions.ExecutionRequest{Action: "stop_blocked", Claim: r.Claim(e.Key), Report: &sessions.TransferReport{Error: err.Error()}})
				return reportErr
			}
		}
		receipt.Phase = "stopping"
		if err := x.save(receipt); err != nil {
			return err
		}
		if err := stopManaged(ctx, p); err != nil {
			return err
		}
		// The process is stopped, so its terminal relay has nothing left to
		// serve. Cancel and unregister it now; the final evidence upload below
		// does not need the terminal.
		x.stopLocal(r.ID)
		cursor, err := flush(ctx, r.NativeKey)
		if err != nil {
			return err
		}
		digest, err := x.Snapshot(ctx, token, r)
		if err != nil {
			return err
		}
		zero := uint32(0)
		receipt.Phase = "stopped"
		receipt.Evidence = &sessions.StopBundleView{Supervisor: processjob.Supervisor(), ActiveProcesses: &zero, InputClosed: true, HistoryOffset: cursor.Offset, HistoryHead: cursor.FileHeadHash, ManifestSHA256: digest}
		if err = x.save(receipt); err != nil {
			return err
		}
	}
	_, err := x.Transport.UpdateExecution(ctx, token, e.Key, sessions.ExecutionRequest{Action: "stopped", Claim: receipt.Claim, HandoffID: e.ActiveHandoff, Evidence: receipt.Evidence})
	return err
}

// Fence stops old controlled operations; it never releases Hub ownership.
func (x *Executor) Fence(ctx context.Context, native string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.fenceLocked(ctx, native)
}

// FenceRejected cannot kill a newer process because an earlier catalog batch
// (which had no claim) arrived after its ownership was registered.
func (x *Executor) FenceRejected(ctx context.Context, native string, rejected *sessions.RunClaim) error {
	if rejected == nil {
		return nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for id := range x.processes {
		if x.receipts[id].NativeKey == native && x.receipts[id].Claim == *rejected {
			return x.fenceLocked(ctx, native)
		}
	}
	return nil
}

func stopManaged(ctx context.Context, p ManagedProcess) error {
	pauseErr := p.Pause(ctx)
	stopErr := p.Stop(ctx)
	return errors.Join(pauseErr, stopErr)
}

func (x *Executor) fenceLocked(ctx context.Context, native string) error {
	var result error
	for id, p := range x.processes {
		if x.receipts[id].NativeKey == native {
			result = errors.Join(result, stopManaged(ctx, p), p.Close())
			delete(x.processes, id)
			x.stopLocal(id)
		}
	}
	x.claimMu.Lock()
	x.claims[native] = nil
	x.claimMu.Unlock()
	return result
}
func (x *Executor) CancelStreams() {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, relay := range x.streams {
		relay.cancel()
	}
}

func (x *Executor) Close() {
	x.CancelStreams()
	x.mu.Lock()
	for _, p := range x.processes {
		_ = p.Close()
	}
	x.mu.Unlock()
	_ = x.WaitStreams()
}

func (x *Executor) WaitStreams() error {
	done := make(chan struct{})
	go func() { x.streamWG.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-time.After(3 * time.Second):
		return errors.New("terminal streams did not join before shutdown")
	}
}

// ResetStream changes the fencing claim when an initializing process becomes managed.
func (x *Executor) ResetStream(id string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.stopLocal(id)
}
