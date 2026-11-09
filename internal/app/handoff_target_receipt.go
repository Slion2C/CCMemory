package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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

func targetReceiptDir(dataDir string) string {
	return filepath.Join(dataDir, "handoff-targets")
}

func targetReceiptPath(dataDir string, record handoff.Record) string {
	return filepath.Join(targetReceiptDir(dataDir), snapshotBaseName(record.ID)+"-"+strconv.Itoa(record.Attempt)+".json")
}

// loadTargetReceipt returns the receipt for this handoff, across attempts. A
// retry increments the attempt but must not create a second target session for
// the same handoff: the receipt identity is the only proof of the thread that
// already exists locally. A corrupt or mismatched receipt is an error: the
// caller must not create a new native session when it cannot prove the
// previous one is gone.
func loadTargetReceipt(dataDir string, record handoff.Record) (*handoffTargetReceipt, bool, error) {
	dir := targetReceiptDir(dataDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	prefix := snapshotBaseName(record.ID) + "-"
	exact := targetReceiptPath(dataDir, record)
	var found *handoffTargetReceipt
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(dir, name)
		receipt, err := readTargetReceipt(path)
		if err != nil {
			return nil, false, err
		}
		if receipt.HandoffID != record.ID || receipt.ThreadID == "" {
			return nil, false, errors.New("本地目标会话记录与当前交接不匹配")
		}
		if receipt.TargetLineageID != "" && record.TargetLineageID != "" && receipt.TargetLineageID != record.TargetLineageID {
			return nil, false, errors.New("本地目标会话记录指向了另一个目标谱系")
		}
		// Prefer the receipt written by the current attempt when several exist;
		// otherwise a stale copy from another attempt is still this handoff's
		// one target session.
		if filepath.Clean(path) == filepath.Clean(exact) {
			return receipt, true, nil
		}
		if found != nil {
			return nil, false, errors.New("存在多个本地目标会话记录，拒绝重新创建目标会话")
		}
		found = receipt
	}
	if found == nil {
		return nil, false, nil
	}
	return found, true, nil
}

func readTargetReceipt(path string) (*handoffTargetReceipt, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var receipt handoffTargetReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, fmt.Errorf("解析本地目标会话记录失败：%w", err)
	}
	return &receipt, nil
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
	if err := atomicfile.Write(path, raw); err != nil {
		return err
	}
	removeOtherTargetReceipts(dataDir, record, path)
	return nil
}

// removeOtherTargetReceipts keeps one receipt per handoff when a retry writes a
// new identity. The receipt is a lookup aid, not an audit log, so a stale
// attempt file must not later look like an ambiguous second target session.
func removeOtherTargetReceipts(dataDir string, record handoff.Record, keep string) {
	dir := targetReceiptDir(dataDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := snapshotBaseName(record.ID) + "-"
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(dir, name)
		if filepath.Clean(path) == filepath.Clean(keep) {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("清理旧的本地目标会话记录失败（%s）：%v", record.ID, err)
		}
	}
}

// clearTargetReceipt removes the receipt after the Hub accepted the bind. A
// missing file is success; a removal error is logged because the stale file is
// harmless (the handoff is no longer assigned) and must not fail the report.
func clearTargetReceipt(dataDir string, record handoff.Record) {
	if err := os.Remove(targetReceiptPath(dataDir, record)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("清理本地目标会话记录失败（%s）：%v", record.ID, err)
	}
}
