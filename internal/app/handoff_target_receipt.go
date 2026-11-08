package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/handoff"
	"agentrepo/internal/platform/atomicfile"
)

// handoffTargetReceipt is the local, durable receipt for the irreversible
// target-session creation. The Hub only learns the thread identity when the
// target_report call succeeds; if that call is lost, this file lets the next
// poll resume the same native thread instead of creating a second one.
type handoffTargetReceipt struct {
	HandoffID          string `json:"handoffId"`
	Attempt            int    `json:"attempt"`
	TargetLineageID    string `json:"targetLineageId,omitempty"`
	ThreadID           string `json:"threadId"`
	NativePath         string `json:"nativePath,omitempty"`
	CWD                string `json:"cwd"`
	TurnStatus         string `json:"turnStatus,omitempty"`
	FirstTurnCompleted bool   `json:"firstTurnCompleted,omitempty"`
	Recovered          bool   `json:"recovered,omitempty"`
}

func targetReceiptPath(dataDir string, record handoff.Record) string {
	return filepath.Join(dataDir, "handoff-targets", snapshotDirName(record.ID, record.Attempt)+".json")
}

// loadTargetReceipt returns the receipt for this exact handoff attempt. A
// corrupt or mismatched receipt is an error: the caller must not create a new
// native session when it cannot prove the previous one is gone.
func loadTargetReceipt(dataDir string, record handoff.Record) (*handoffTargetReceipt, bool, error) {
	raw, err := os.ReadFile(targetReceiptPath(dataDir, record))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var receipt handoffTargetReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, false, fmt.Errorf("解析本地目标会话记录失败：%w", err)
	}
	if receipt.HandoffID != record.ID || receipt.Attempt != record.Attempt || receipt.ThreadID == "" {
		return nil, false, errors.New("本地目标会话记录与当前交接不匹配")
	}
	if receipt.TargetLineageID != "" && record.TargetLineageID != "" && receipt.TargetLineageID != record.TargetLineageID {
		return nil, false, errors.New("本地目标会话记录指向了另一个目标谱系")
	}
	return &receipt, true, nil
}

// saveTargetReceipt writes the identity immediately after thread/start returns.
// It must happen before the Hub report so a lost report cannot hide the
// already-created thread from the next poll.
func saveTargetReceipt(dataDir string, record handoff.Record, result appserver.CreateResult) error {
	if result.ThreadID == "" {
		return errors.New("目标会话没有线程身份，拒绝写入本地回执")
	}
	receipt := handoffTargetReceipt{
		HandoffID:          record.ID,
		Attempt:            record.Attempt,
		TargetLineageID:    record.TargetLineageID,
		ThreadID:           result.ThreadID,
		NativePath:         result.NativePath,
		CWD:                record.TargetCwd,
		TurnStatus:         result.TurnStatus,
		FirstTurnCompleted: result.FirstTurnCompleted,
		Recovered:          result.Recovered,
	}
	raw, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	path := targetReceiptPath(dataDir, record)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(path, raw)
}

// clearTargetReceipt removes the receipt after the Hub accepted the bind. A
// missing file is success; a removal error is logged because the stale file is
// harmless (the handoff is no longer assigned) and must not fail the report.
func clearTargetReceipt(dataDir string, record handoff.Record) {
	if err := os.Remove(targetReceiptPath(dataDir, record)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("清理本地目标会话记录失败（%s）：%v", record.ID, err)
	}
}
