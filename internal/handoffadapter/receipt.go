package handoffadapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agentrepo/internal/handoff"
	"agentrepo/internal/platform/atomicfile"
)

// Receipt is the local, durable receipt for the irreversible target-session
// creation. The Hub only learns the thread identity when the target report
// succeeds; if that report is lost, this file lets the next poll resume the
// same native session instead of creating a second one.
type Receipt struct {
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

// ReceiptStore owns the local target receipt layout.
type ReceiptStore struct {
	DataDir string
}

func (s ReceiptStore) Dir() string {
	return filepath.Join(s.DataDir, "handoff-targets")
}

// Path returns the receipt path for the current attempt.
func (s ReceiptStore) Path(record handoff.Record) string {
	return filepath.Join(s.Dir(), SafeName(record.ID)+"-"+strconv.Itoa(record.Attempt)+".json")
}

// Load returns the receipt for this handoff across attempts. A retry increments
// the attempt but must not create a second target session for the same
// handoff. A corrupt or mismatched receipt is an error: the caller must not
// create a new native session when it cannot prove the previous one is gone.
func (s ReceiptStore) Load(record handoff.Record) (*Receipt, bool, error) {
	dir := s.Dir()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	prefix := SafeName(record.ID) + "-"
	exact := s.Path(record)
	var found *Receipt
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(dir, name)
		receipt, err := readReceipt(path)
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

func readReceipt(path string) (*Receipt, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var receipt Receipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, fmt.Errorf("解析本地目标会话记录失败：%w", err)
	}
	return &receipt, nil
}

// Save writes the identity immediately after native creation returns. It must
// happen before the Hub report so a lost report cannot hide the already-created
// session from the next poll.
func (s ReceiptStore) Save(record handoff.Record, created CreatedSession) error {
	if created.ThreadID == "" {
		return errors.New("目标会话没有线程身份，拒绝写入本地回执")
	}
	receipt := Receipt{
		HandoffID:          record.ID,
		Attempt:            record.Attempt,
		TargetLineageID:    record.TargetLineageID,
		ThreadID:           created.ThreadID,
		NativePath:         created.NativePath,
		CWD:                record.TargetCwd,
		TurnStatus:         created.TurnStatus,
		FirstTurnCompleted: created.FirstTurnCompleted,
		Recovered:          created.Recovered,
	}
	raw, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	path := s.Path(record)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := atomicfile.Write(path, raw); err != nil {
		return err
	}
	s.removeOthers(record, path)
	return nil
}

// removeOthers keeps one receipt per handoff when a retry writes a new
// identity. The receipt is a lookup aid, not an audit log.
func (s ReceiptStore) removeOthers(record handoff.Record, keep string) {
	dir := s.Dir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := SafeName(record.ID) + "-"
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

// Clear removes the receipt after the Hub accepted the bind. A missing file is
// success; a removal error is logged because the stale file is harmless.
func (s ReceiptStore) Clear(record handoff.Record) {
	if err := os.Remove(s.Path(record)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("清理本地目标会话记录失败（%s）：%v", record.ID, err)
	}
}
