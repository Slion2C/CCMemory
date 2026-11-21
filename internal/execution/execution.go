package execution

import (
	"context"
	"errors"
	"fmt"
)

var (
	ErrExecutionConflict = errors.New("执行状态冲突，未授权启动")
	ErrExecutionFenced   = errors.New("运行权已失效，请停止旧受管会话操作")
	ErrExecutionMissing  = errors.New("平台会话不存在")
)

const (
	RunStarting = "starting"
	RunRunning  = "running"
	RunStopping = "stopping"
	RunUnknown  = "stop_unknown"
	RunStopped  = "stopped"
)

// RunClaim binds every write to a process instance, not merely a device token.
type RunClaim struct {
	SessionKey   string `json:"sessionKey"`
	RunID        string `json:"runId"`
	DeviceID     string `json:"deviceId"`
	RuntimeID    string `json:"runtimeId"`
	OwnerVersion int64  `json:"ownerVersion"`
}

type RunView struct {
	CWD               string `json:"cwd,omitempty"`
	Agent             string `json:"agent,omitempty"`
	FailureReason     string `json:"failureReason,omitempty"`
	RuntimeGeneration int64  `json:"runtimeGeneration,omitempty"`
	CopyID            string `json:"copyId,omitempty"`
	Home              string `json:"home,omitempty"`
	ID                string `json:"id"`
	DeviceID          string `json:"deviceId"`
	RuntimeID         string `json:"runtimeId"`
	NativeKey         string `json:"nativeKey"`
	OwnerVersion      int64  `json:"ownerVersion"`
	State             string `json:"state"`
}

func (r RunView) Claim(key string) RunClaim {
	return RunClaim{key, r.ID, r.DeviceID, r.RuntimeID, r.OwnerVersion}
}

// StopBundleView is emitted only after input closure, OS job termination/zero
// verification, durable history acknowledgement and native package upload.
type StopBundleView struct {
	Supervisor      string  `json:"supervisor"`
	ActiveProcesses *uint32 `json:"activeProcesses"`
	InputClosed     bool    `json:"inputClosed"`
	HistoryOffset   int64   `json:"historyOffset"`
	HistoryHead     string  `json:"historyHead"`
	ManifestSHA256  string  `json:"manifestSha256"`
}

type HandoffView struct {
	ID        string          `json:"id"`
	SourceRun string          `json:"sourceRun"`
	Target    RunView         `json:"target"`
	State     string          `json:"state"`
	Evidence  *StopBundleView `json:"evidence,omitempty"`
}

// ExecutionView is the compatibility presentation for existing terminals and
// UI. The sole durable facts are protocol lineage/Run/Copy records; operation
// progress is coordinated above that framework.
type ExecutionView struct {
	Inputs        []QueuedInput          `json:"inputs,omitempty"`
	Transfer      *TransferView          `json:"transfer,omitempty"`
	Key           string                 `json:"key"`
	OwnerVersion  int64                  `json:"ownerVersion"`
	CurrentRun    string                 `json:"currentRun"`
	Runs          map[string]RunView     `json:"runs"`
	Handoffs      map[string]HandoffView `json:"handoffs"`
	ActiveHandoff string                 `json:"activeHandoff,omitempty"`
	InputVersion  int64                  `json:"inputLockVersion"`
	InputHolder   string                 `json:"inputHolder,omitempty"`
}

type ExecutionRequest struct {
	InputID        string          `json:"inputId,omitempty"`
	InputText      string          `json:"inputText,omitempty"`
	FailureStopped bool            `json:"failureStopped,omitempty"`
	TargetCWD      string          `json:"targetCwd,omitempty"`
	Report         *TransferReport `json:"report,omitempty"`
	Action         string          `json:"action"`
	Run            RunView         `json:"run,omitempty"`
	Claim          RunClaim        `json:"claim,omitempty"`
	HandoffID      string          `json:"handoffId,omitempty"`
	Evidence       *StopBundleView `json:"evidence,omitempty"`
	InputHolder    string          `json:"inputHolder,omitempty"`
	InputVersion   int64           `json:"inputLockVersion,omitempty"`
}

// ExecutionStore serializes the transition and its durable write in one
// transaction. History fencing must use the same writer transaction boundary.
type ExecutionStore interface {
	ChangeExecution(context.Context, string, func(*ExecutionView) error) (ExecutionView, error)
	ReadExecution(context.Context, string) (ExecutionView, error)
	ListExecutions(context.Context) ([]ExecutionView, error)
}

type Executions struct{ store ExecutionStore }

func NewExecutions(store ExecutionStore) *Executions { return &Executions{store: store} }
func (s *Executions) Get(ctx context.Context, key string) (ExecutionView, error) {
	return s.store.ReadExecution(ctx, key)
}
func (s *Executions) List(ctx context.Context) ([]ExecutionView, error) {
	return s.store.ListExecutions(ctx)
}

func (s *Executions) Apply(ctx context.Context, key string, q ExecutionRequest) (ExecutionView, error) {
	if key == "" || len(key) > 256 {
		return ExecutionView{}, ErrExecutionConflict
	}
	return s.store.ChangeExecution(ctx, key, func(e *ExecutionView) error { return e.apply(q) })
}

func (e *ExecutionView) Fence(c RunClaim, allowStopping bool) error {
	r, ok := e.Runs[e.CurrentRun]
	if !ok || c != r.Claim(e.Key) || (r.State != "initializing" && r.State != RunStarting && r.State != RunRunning && !(allowStopping && (r.State == RunStopping || r.State == RunUnknown))) {
		return ErrExecutionFenced
	}
	return nil
}

func validRun(r RunView) bool {
	return r.ID != "" && len(r.ID) <= 128 && r.DeviceID != "" && r.RuntimeID != "" && r.NativeKey != ""
}
func sameRun(a, b RunView) bool {
	return a.ID == b.ID && a.DeviceID == b.DeviceID && a.RuntimeID == b.RuntimeID && a.NativeKey == b.NativeKey
}

func (e *ExecutionView) apply(q ExecutionRequest) error {
	if e.Runs == nil {
		e.Runs = map[string]RunView{}
		e.Handoffs = map[string]HandoffView{}
	}
	r := e.Runs[e.CurrentRun]
	if r.RuntimeGeneration > 0 {
		switch q.Action {
		case "permit", "running", "stopped", "start_failed", "unknown":
			return ErrExecutionConflict
		}
	}
	switch q.Action {
	case "queue_input", "reserve_input", "ack_input":
		return e.queueInput(q)
	case "prepare", "retry", "transfer_report", "start_failed", "stop_blocked":
		return e.transfer(q)
	case "start":
		if e.Transfer != nil && e.Transfer.Phase != "complete" {
			return ErrExecutionConflict
		}
		if !validRun(q.Run) {
			return ErrExecutionConflict
		}
		if old, ok := e.Runs[q.Run.ID]; ok {
			if sameRun(old, q.Run) {
				return nil
			}
			return ErrExecutionConflict
		}
		if e.CurrentRun != "" && r.State != "not_started" && r.State != "failed" && r.State != RunStopped {
			return ErrExecutionConflict
		}
		q.Run.OwnerVersion = e.OwnerVersion + 1
		q.Run.State = RunStarting
		e.OwnerVersion = q.Run.OwnerVersion
		e.CurrentRun = q.Run.ID
		e.Transfer = nil
		e.ActiveHandoff = ""
		e.Runs[q.Run.ID] = q.Run
	case "running":
		if err := e.Fence(q.Claim, false); err != nil {
			return err
		}
		r.State = RunRunning
		e.Runs[r.ID] = r
		if e.Transfer != nil && e.Transfer.Target.ID == r.ID {
			e.Transfer.Phase = "complete"
			e.Transfer.Error = ""
		}
	case "permit":
		if err := e.Fence(q.Claim, false); err != nil {
			return err
		}
		if r.State != RunStarting {
			return ErrExecutionConflict
		}
	case "handoff":
		if q.HandoffID == "" || len(q.HandoffID) > 128 || !validRun(q.Run) {
			return ErrExecutionConflict
		}
		if h, ok := e.Handoffs[q.HandoffID]; ok {
			if sameRun(h.Target, q.Run) && h.State != "cancelled" {
				return nil
			}
			if !sameRun(h.Target, q.Run) || h.State != "cancelled" || h.SourceRun != r.ID {
				return ErrExecutionConflict
			}
		}
		if r.State != RunRunning || e.ActiveHandoff != "" || q.Run.ID == r.ID || q.Run.NativeKey != r.NativeKey {
			return ErrExecutionConflict
		}
		if _, exists := e.Runs[q.Run.ID]; exists {
			return ErrExecutionConflict
		}
		q.Run.State = "pending"
		q.Run.OwnerVersion = 0
		e.Handoffs[q.HandoffID] = HandoffView{ID: q.HandoffID, SourceRun: r.ID, Target: q.Run, State: "stopping"}
		e.ActiveHandoff = q.HandoffID
		r.State = RunStopping
		e.Runs[r.ID] = r
		e.clearInput()
	case "stopped":
		h, ok := e.Handoffs[q.HandoffID]
		if !ok || h.SourceRun != q.Claim.RunID || q.Claim != r.Claim(e.Key) {
			return ErrExecutionFenced
		}
		if h.Evidence != nil {
			return nil
		}
		if e.ActiveHandoff != h.ID || (r.State != RunStopping && r.State != RunUnknown) {
			return ErrExecutionConflict
		}
		p := q.Evidence
		if p == nil || !p.InputClosed || !ValidStopSupervisor(p.Supervisor) || p.ActiveProcesses == nil || *p.ActiveProcesses != 0 || p.HistoryOffset < 0 || p.HistoryHead == "" || len(p.ManifestSHA256) != 64 {
			return fmt.Errorf("%w：停止证据不完整", ErrExecutionConflict)
		}
		h.Evidence = p
		h.State = "ready"
		e.Handoffs[h.ID] = h
		r.State = RunStopped
		e.Runs[r.ID] = r
		if e.Transfer != nil && e.Transfer.ID == h.ID {
			e.Transfer.Phase = "importing"
		}
	case "activate":
		h, ok := e.Handoffs[q.HandoffID]
		if !ok {
			return ErrExecutionConflict
		}
		if h.State == "activated" {
			return nil
		}
		if e.ActiveHandoff != h.ID || h.State != "ready" || h.Evidence == nil || r.State != RunStopped {
			return ErrExecutionConflict
		}
		e.OwnerVersion++
		target := h.Target
		target.OwnerVersion = e.OwnerVersion
		target.State = RunStarting
		e.Runs[target.ID] = target
		e.CurrentRun = target.ID
		h.State = "activated"
		e.Handoffs[h.ID] = h
		e.ActiveHandoff = ""
		e.clearInput()
	case "input":
		if q.Claim.RunID != "" {
			if err := e.Fence(q.Claim, false); err != nil {
				return err
			}
		}
		if (r.State != RunRunning && r.State != "initializing") || q.InputVersion != e.InputVersion {
			return ErrExecutionConflict
		}
		if q.InputHolder != e.InputHolder {
			e.InputVersion++
			e.InputHolder = q.InputHolder
		}
	case "control":
		if err := e.Fence(q.Claim, false); err != nil {
			return err
		}
		if (r.State != RunRunning && r.State != "initializing") || q.InputVersion != e.InputVersion || q.InputHolder == "" || q.InputHolder != e.InputHolder {
			return ErrExecutionFenced
		}
	case "unknown":
		if r.State != RunStopped && r.ID != "" {
			r.State = RunUnknown
			e.Runs[r.ID] = r
			e.clearInput()
		}
	default:
		return ErrExecutionConflict
	}
	return nil
}

// Control serializes a bounded terminal write with ownership/input changes.
func (s *Executions) Control(ctx context.Context, key string, q ExecutionRequest, send func() error) error {
	_, err := s.store.ChangeExecution(ctx, key, func(e *ExecutionView) error {
		q.Action = "control"
		if err := e.apply(q); err != nil {
			return err
		}
		return send()
	})
	return err
}

func (e *ExecutionView) clearInput() { e.InputVersion++; e.InputHolder = "" }

// Recover never treats a service restart, disconnect or changed runtime as a
// stop acknowledgement. Ready handoffs keep their already durable evidence.
func (s *Executions) Recover(ctx context.Context, deviceID, runtimeID string) error {
	all, err := s.List(ctx)
	if err != nil {
		return err
	}
	for _, e := range all {
		_, err = s.store.ChangeExecution(ctx, e.Key, func(current *ExecutionView) error {
			r := current.Runs[current.CurrentRun]
			if r.RuntimeGeneration > 0 {
				return nil
			}
			if t := current.Transfer; t != nil && (t.Phase == "target" || t.Phase == "importing") && (deviceID == "" || (t.Target.DeviceID == deviceID && (runtimeID == "" || t.Target.RuntimeID != runtimeID))) {
				t.Phase = "failed"
				t.Error = "目标 Runner 连接中断，请上线后按原交接重试"
			}
			if deviceID == "" || (r.DeviceID == deviceID && (runtimeID == "" || r.RuntimeID != runtimeID)) {
				return current.apply(ExecutionRequest{Action: "unknown"})
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
