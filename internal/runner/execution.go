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

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions"
)

type ExecutionTransport interface {
	Executions(context.Context, string) ([]sessions.Execution, error)
	UpdateExecution(context.Context, string, string, sessions.ExecutionRequest) (sessions.Execution, error)
}

// ManagedProcess closes ALL input before terminating and verifying its OS job.
// Stop must return only after the entire managed job has zero active processes.
type ManagedProcess interface {
	Pause(context.Context) error
	Stop(context.Context) error
	Close() error
}

type runReceipt struct {
	Claim     sessions.RunClaim      `json:"claim"`
	NativeKey string                 `json:"nativeKey"`
	Phase     string                 `json:"phase"`
	Evidence  *sessions.StopEvidence `json:"evidence,omitempty"`
}

// Executor retains a durable start receipt before creating any process. An
// ambiguous receipt after a crash is never retried as a fresh process launch.
type Executor struct {
	mu                  sync.Mutex
	claimMu             sync.RWMutex
	Dir                 string
	Transport           ExecutionTransport
	Start               func(context.Context, sessions.Run) (ManagedProcess, error)
	Snapshot            func(context.Context, string, sessions.Run) (string, error)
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
			}
		}
		if r.DeviceID != x.deviceID || r.RuntimeID != x.runtimeID {
			continue
		}
		switch r.State {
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

func (x *Executor) start(ctx context.Context, token string, e sessions.Execution, r sessions.Run) error {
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
	return err
}

func (x *Executor) stop(ctx context.Context, token string, e sessions.Execution, r sessions.Run, flush func(context.Context, string) (sessions.HistoryCursor, error)) error {
	receipt, ok := x.receipts[r.ID]
	if !ok {
		return sessions.ErrExecutionConflict
	}
	if receipt.Evidence == nil {
		p := x.processes[r.ID]
		if p == nil {
			return sessions.ErrExecutionConflict
		}
		if err := stopManaged(ctx, p); err != nil {
			return err
		}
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
		receipt.Evidence = &sessions.StopEvidence{Supervisor: "windows-job", ActiveProcesses: &zero, InputClosed: true, HistoryOffset: cursor.Offset, HistoryHead: cursor.FileHeadHash, ManifestSHA256: digest}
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
		}
	}
	x.claimMu.Lock()
	x.claims[native] = nil
	x.claimMu.Unlock()
	return result
}
func (x *Executor) Close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, p := range x.processes {
		_ = p.Close()
	}
}
