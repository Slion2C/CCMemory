package execution

import "fmt"

// TransferView records the user workflow separately from the execution authority.
// Preflight never changes the current run; only #24 stop evidence can release it.
type TransferView struct {
	ID              string        `json:"id"`
	Source          RunView       `json:"source"`
	Target          RunView       `json:"target"`
	TargetCWD       string        `json:"targetCwd"`
	Phase           string        `json:"phase"`
	Error           string        `json:"error,omitempty"`
	Attempt         int           `json:"attempt"`
	PreviewSHA      string        `json:"previewSha,omitempty"`
	SourceWorkspace RepoWorkspace `json:"sourceWorkspace"`
}
type TransferReport struct {
	CopyID      string        `json:"copyId,omitempty"`
	Attempt     int           `json:"attempt"`
	Phase       string        `json:"phase"`
	Error       string        `json:"error,omitempty"`
	ManifestSHA string        `json:"manifestSha,omitempty"`
	Workspace   RepoWorkspace `json:"workspace"`
}

func CheckTransferWorkspace(w RepoWorkspace) error {
	if !w.IsGit || w.LocalOnly || w.RepoKey == "" {
		return fmt.Errorf("工作区必须是配置了远程地址的 Git 仓库")
	}
	if !w.StatusKnown || !w.Clean {
		return fmt.Errorf("工作区状态未知或有未提交修改，请先提交或清理")
	}
	if len(w.HeadSHA) != 40 && len(w.HeadSHA) != 64 {
		return fmt.Errorf("工作区没有确定的 Git commit")
	}
	return nil
}

func (e *ExecutionView) transfer(q ExecutionRequest) error {
	r := e.Runs[e.CurrentRun]
	t := e.Transfer
	switch q.Action {
	case "stop_blocked":
		if t == nil || t.Phase != "stopping" || q.Claim != r.Claim(e.Key) || q.Report == nil || q.Report.Error == "" || r.State != RunStopping {
			return ErrExecutionConflict
		}
		h := e.Handoffs[t.ID]
		if h.Evidence != nil {
			return ErrExecutionConflict
		}
		h.State = "cancelled"
		e.Handoffs[t.ID] = h
		e.ActiveHandoff = ""
		r.State = RunRunning
		e.Runs[r.ID] = r
		t.Phase = "failed"
		t.Error = q.Report.Error
	case "start_failed":
		if t == nil || t.Target.ID != r.ID || q.Report == nil || q.Report.Error == "" || q.Claim != r.Claim(e.Key) {
			return ErrExecutionConflict
		}
		if r.State != RunStarting && r.State != RunStopped && r.State != RunUnknown {
			return ErrExecutionConflict
		}
		if r.State == RunStarting || r.State == RunUnknown {
			r.State = RunUnknown
			if q.FailureStopped {
				r.State = RunStopped
			}
			e.Runs[r.ID] = r
		}
		t.Phase = "failed"
		t.Error = q.Report.Error
	case "prepare":
		for _, input := range e.Inputs {
			if input.State == "sending" {
				return fmt.Errorf("仍有输入投递等待确认，暂不能接力")
			}
		}
		if t != nil && t.ID == q.HandoffID {
			if sameRun(t.Target, q.Run) && t.TargetCWD == q.TargetCWD {
				return nil
			}
			return ErrExecutionConflict
		}
		if q.HandoffID == "" || len(q.HandoffID) > 128 || !validRun(q.Run) || q.TargetCWD == "" || q.Run.NativeKey != r.NativeKey || q.Run.ID == r.ID {
			return ErrExecutionConflict
		}
		if t != nil && t.Phase != "complete" && t.Phase != "failed" {
			return ErrExecutionConflict
		}
		if r.State != RunRunning && r.State != RunStopped {
			return ErrExecutionConflict
		}
		if _, exists := e.Runs[q.Run.ID]; exists {
			return ErrExecutionConflict
		}
		if _, exists := e.Handoffs[q.HandoffID]; exists {
			return ErrExecutionConflict
		}
		next := &TransferView{ID: q.HandoffID, Source: r, Target: q.Run, TargetCWD: q.TargetCWD, Phase: "source", Attempt: 1}
		next.Target.OwnerVersion = 0
		next.Target.State = "pending"
		if r.State == RunStopped {
			if t == nil || t.SourceWorkspace.HeadSHA == "" {
				return ErrExecutionConflict
			}
			h, ok := e.Handoffs[t.ID]
			if !ok || h.Evidence == nil || e.Runs[h.SourceRun].State != RunStopped {
				return ErrExecutionConflict
			}
			next.SourceWorkspace = t.SourceWorkspace
			// The stopped current run may be a target that failed to start.
			// Its predecessor still owns the saved native-package references.
			next.Source = t.Source
			next.PreviewSHA = h.Evidence.ManifestSHA256
			next.Phase = "target"
			e.CurrentRun = h.SourceRun
			e.Handoffs[next.ID] = HandoffView{ID: next.ID, SourceRun: h.SourceRun, Target: next.Target, State: "ready", Evidence: h.Evidence}
			e.ActiveHandoff = next.ID
		}
		e.Transfer = next
	case "retry":
		if t == nil || t.ID != q.HandoffID || t.Phase != "failed" {
			return ErrExecutionConflict
		}
		if r.State != RunRunning && r.State != RunStopped {
			return ErrExecutionConflict
		}
		if r.ID == t.Target.ID {
			if r.State != RunStopped || !validRun(q.Run) || q.Run.ID == r.ID || q.Run.DeviceID != r.DeviceID || q.Run.NativeKey != r.NativeKey {
				return ErrExecutionConflict
			}
			if _, exists := e.Runs[q.Run.ID]; exists {
				return ErrExecutionConflict
			}
			h := e.Handoffs[t.ID]
			if h.Evidence == nil {
				return ErrExecutionConflict
			}
			q.Run.OwnerVersion = 0
			q.Run.State = "pending"
			t.Target = q.Run
			h.Target = q.Run
			h.State = "ready"
			e.Handoffs[h.ID] = h
			e.CurrentRun = h.SourceRun
			e.ActiveHandoff = h.ID
			r = e.Runs[e.CurrentRun]
		} else if q.Run.RuntimeID != "" {
			if q.Run.DeviceID != t.Target.DeviceID || q.Run.NativeKey != t.Target.NativeKey {
				return ErrExecutionConflict
			}
			t.Target.RuntimeID = q.Run.RuntimeID
			if h, ok := e.Handoffs[t.ID]; ok {
				h.Target = t.Target
				e.Handoffs[t.ID] = h
			}
		}
		t.Attempt++
		t.Error = ""
		if r.State == RunStopped {
			t.Phase = "target"
			t.PreviewSHA = e.Handoffs[t.ID].Evidence.ManifestSHA256
		} else {
			t.Phase = "source"
		}
	case "transfer_report":
		if t == nil || q.Report == nil {
			return ErrExecutionConflict
		}
		p := q.Report
		if p.Attempt != t.Attempt || p.Phase != t.Phase {
			return ErrExecutionConflict
		}
		actor := t.Target
		if t.Phase == "source" {
			actor = t.Source
		}
		if q.Claim != actor.Claim(e.Key) {
			return ErrExecutionFenced
		}
		if t.Phase != "source" && t.Phase != "target" && t.Phase != "importing" {
			return ErrExecutionConflict
		}
		if p.Error != "" {
			t.Error = p.Error
			t.Phase = "failed"
			return nil
		}
		switch t.Phase {
		case "source":
			if err := CheckTransferWorkspace(p.Workspace); err != nil {
				t.Error = err.Error()
				t.Phase = "failed"
				return nil
			}
			if len(p.ManifestSHA) != 64 {
				return ErrExecutionConflict
			}
			t.SourceWorkspace = p.Workspace
			t.PreviewSHA = p.ManifestSHA
			t.Phase = "target"
		case "target", "importing":
			if err := CheckTransferWorkspace(p.Workspace); err != nil {
				t.Error = err.Error()
				t.Phase = "failed"
				return nil
			}
			if p.Workspace.RepoKey != t.SourceWorkspace.RepoKey || p.Workspace.HeadSHA != t.SourceWorkspace.HeadSHA || p.Workspace.CWD != t.TargetCWD {
				t.Error = "目标工作区必须与源工作区属于同一仓库、同一 Git commit"
				t.Phase = "failed"
				return nil
			}
			if t.Phase == "target" {
				if r.State == RunStopped {
					t.Phase = "importing"
					return nil
				}
				if err := e.apply(ExecutionRequest{Action: "handoff", HandoffID: t.ID, Run: t.Target}); err != nil {
					return err
				}
				t.Phase = "stopping"
			} else {
				if p.CopyID != "" {
					t.Target.CopyID = p.CopyID
					h := e.Handoffs[t.ID]
					h.Target.CopyID = p.CopyID
					e.Handoffs[t.ID] = h
				}
				if err := e.apply(ExecutionRequest{Action: "activate", HandoffID: t.ID}); err != nil {
					return err
				}
				t.Phase = "starting"
			}
		}
	}
	return nil
}
