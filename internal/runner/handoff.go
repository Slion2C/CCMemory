package runner

import (
	"context"
	"errors"
	"fmt"

	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/sessions"
)

var (
	// ErrHandoffNotManaged means the requested lineage has no run this Runner
	// currently manages. A cross-agent handoff must never claim a stop it did
	// not perform.
	ErrHandoffNotManaged = errors.New("源会话不是本机当前受管的 Run")
	// ErrHandoffStopUnproven means the stop returned without the exact
	// evidence a handoff cut requires.
	ErrHandoffStopUnproven = errors.New("停止证明或最终历史不完整")
)

// HandoffStop is the proven stop and the native identity a local cut needs.
type HandoffStop struct {
	Supervisor       string
	InputClosed      bool
	ActiveProcesses  int
	FinalHistoryHead string
	ExitError        string
	Session          sessions.Session
	CopyID           string
}

// StopForHandoff reuses the same-agent stop path for a cross-agent handoff:
// it stops the managed process, captures the final native state, uploads the
// final history, and records stop evidence on the lineage. It returns only
// after the Hub accepted that evidence.
//
// The method serializes with Step. A caller that is not the runner's tick
// goroutine still observes a consistent receipts/processes view.
func (p *ProtocolRunner) StopForHandoff(ctx context.Context, lineageID string) (HandoffStop, error) {
	p.runMu.Lock()
	defer p.runMu.Unlock()
	// A handoff cut must not report stop evidence before its final checkpoint
	// upload finished. Raise the blocking marker for this stop and lower it when
	// the stop path returns, so later periodic captures stay asynchronous.
	p.blockingPublish.Store(true)
	defer p.blockingPublish.Store(false)

	if p.token == "" {
		return HandoffStop{}, ErrHandoffNotManaged
	}
	snap, err := p.Transport.ProtocolSnapshot(ctx, p.token)
	if err != nil {
		return HandoffStop{}, err
	}
	id := ""
	for i := range snap.States {
		if snap.States[i].ID == lineageID {
			id = snap.States[i].CurrentRun
			break
		}
	}
	if id == "" {
		return HandoffStop{}, ErrHandoffNotManaged
	}
	receipt, ok := p.receipts[id]
	if !ok || receipt.LineageID != lineageID {
		return HandoffStop{}, ErrHandoffNotManaged
	}
	if receipt.Evidence == nil {
		if p.processes[id] == nil {
			return HandoffStop{}, ErrHandoffNotManaged
		}
		if err := p.stopLocal(ctx, id); err != nil {
			return HandoffStop{}, err
		}
		receipt = p.receipts[id]
	}
	if receipt.Phase != "acknowledged" {
		if err := p.report(ctx, receipt); err != nil {
			return HandoffStop{}, err
		}
		receipt = p.receipts[id]
	}
	if receipt.Orphaned {
		return HandoffStop{}, ErrHandoffNotManaged
	}
	evidence := receipt.Evidence
	if evidence == nil || !evidence.InputClosed || evidence.ActiveProcesses == nil ||
		*evidence.ActiveProcesses != 0 || !evidence.FinalHistory.Valid() {
		return HandoffStop{}, ErrHandoffStopUnproven
	}
	item, err := p.handoffSession(ctx, receipt)
	if err != nil {
		return HandoffStop{}, err
	}
	return HandoffStop{
		Supervisor:       evidence.Supervisor,
		InputClosed:      evidence.InputClosed,
		ActiveProcesses:  int(*evidence.ActiveProcesses),
		FinalHistoryHead: evidence.FinalHistory.Hash,
		ExitError:        evidence.ExitError,
		Session:          item,
		CopyID:           receipt.Copy.ID,
	}, nil
}

func (p *ProtocolRunner) handoffSession(ctx context.Context, receipt ProtocolReceipt) (sessions.Session, error) {
	if p.Source == nil {
		return sessions.Session{}, errors.New("Runner 缺少本地会话源，无法生成原生快照")
	}
	items, _, err := p.Source.Snapshot(ctx, p.device)
	if err != nil {
		return sessions.Session{}, err
	}
	copy := receipt.Copy
	for _, item := range items {
		if copy.NativeKey != "" && item.Key != copy.NativeKey {
			continue
		}
		if copy.HomeID != "" && item.Home != "" && !pathidentity.SameHome(item.Home, copy.HomeID) {
			continue
		}
		if item.File == "" || item.Agent == "" || item.ID == "" {
			continue
		}
		return item, nil
	}
	return sessions.Session{}, fmt.Errorf("%w：找不到原生会话文件", ErrHandoffNotManaged)
}
