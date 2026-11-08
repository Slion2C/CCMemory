package execution

import "fmt"

// UnconfirmedInputReason names the first input that a stop would lose, or
// returns an empty string when every queued input is delivered and no input
// lock is held. Callers use it before stopping a session for a handoff.
func UnconfirmedInputReason(executions []ExecutionView, lineageID string) string {
	for _, execution := range executions {
		if execution.Key != lineageID {
			continue
		}
		if execution.InputHolder != "" {
			return "源会话仍有等待确认的输入"
		}
		for _, input := range execution.Inputs {
			if input.State != "delivered" {
				return "源会话仍有未确认的输入"
			}
		}
	}
	return ""
}

type QueuedInput struct {
	ID    string `json:"id"`
	Text  string `json:"text"`
	State string `json:"state"`
	RunID string `json:"runId,omitempty"`
}

func (e *ExecutionView) queueInput(q ExecutionRequest) error {
	if q.InputID == "" || len(q.InputID) > 128 {
		return ErrExecutionConflict
	}
	if q.Action == "queue_input" {
		for _, i := range e.Inputs {
			if i.ID == q.InputID {
				if i.Text != q.InputText {
					return ErrExecutionConflict
				}
				return nil
			}
		}
		if len(q.InputText) == 0 || len(q.InputText) > 64<<10 {
			return fmt.Errorf("输入必须在 1 到 65536 字节之间")
		}
		if len(e.Inputs) >= 1024 {
			return fmt.Errorf("输入队列记录已达上限")
		}
		r := e.Runs[e.CurrentRun]
		if r.State != RunRunning && (e.Transfer == nil || e.Transfer.Phase == "complete") {
			return ErrExecutionConflict
		}
		total := len(q.InputText)
		for _, i := range e.Inputs {
			if i.State != "delivered" {
				total += len(i.Text)
			}
		}
		if total > 1<<20 {
			return fmt.Errorf("待投递输入超过 1 MiB")
		}
		e.Inputs = append(e.Inputs, QueuedInput{ID: q.InputID, Text: q.InputText, State: "queued"})
		return nil
	}
	if err := e.Fence(q.Claim, false); err != nil {
		return err
	}
	r := e.Runs[e.CurrentRun]
	if r.State != RunRunning || (e.Transfer != nil && e.Transfer.Phase != "complete") {
		return ErrExecutionConflict
	}
	for n := range e.Inputs {
		i := &e.Inputs[n]
		if i.ID != q.InputID {
			if i.State != "delivered" {
				return ErrExecutionConflict
			}
			continue
		}
		if i.RunID != "" && i.RunID != r.ID {
			return fmt.Errorf("输入投递结果未知，禁止向另一运行实例重放")
		}
		if q.Action == "reserve_input" {
			i.RunID = r.ID
			if i.State != "delivered" {
				i.State = "sending"
			}
			return nil
		}
		if i.RunID != r.ID {
			return ErrExecutionConflict
		}
		i.State = "delivered"
		return nil
	}
	return ErrExecutionConflict
}
