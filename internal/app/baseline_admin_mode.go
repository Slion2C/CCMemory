package app

// Offline baseline task administration is exposed as one local operator
// command, selected by Kind BaselineTasks. Run dispatches it before the port
// check, recovery-engine construction, path resolution, directory creation and
// every lock of the server modes. The only lock is the one the offline API
// takes for its own action, so a missing data directory stays missing and an
// occupied one is reported without changing anything.
//
// The command never contacts the Hub, stops a process, reads a native home,
// advances the local ledger or deletes a CAS object. Its JSON output is the
// safe listing view or the discard receipt, never a raw path, task body, saved
// request, nonce or log text.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions/lineage"
)

// baselineAbsentLedger aliases the engine constant used by the offline API.
const baselineAbsentLedger = runnerengine.BaselineAbsentLedger

// BaselineAdminAction selects one offline baseline task operation.
type BaselineAdminAction string

const (
	// BaselineAdminList is the default action: report every private baseline
	// task as a safe view without changing anything.
	BaselineAdminList BaselineAdminAction = "list"
	// BaselineAdminDiscard quarantines and removes exactly one held or refused
	// task, and only after every expected value still matches.
	BaselineAdminDiscard BaselineAdminAction = "discard"
)

// BaselineAdminRequest is the operator's explicit request. The data directory
// stays on Config. The identifiers are opaque protocol values and the
// fingerprints are what the operator observed in an earlier listing; nothing
// here is a native path or task body.
type BaselineAdminRequest struct {
	Action                    BaselineAdminAction
	LineageID                 string
	ExpectedCheckpointID      string
	ExpectedLedgerFingerprint string
	ExpectedTaskSHA256        string
}

// runBaselineAdmin executes one offline baseline administration command. It
// validates the request before it touches the data directory, writes only the
// safe JSON view or receipt, and returns API errors unchanged so a cancelled
// context still matches context.Canceled.
func runBaselineAdmin(ctx context.Context, cfg Config) error {
	if cfg.BaselineAdmin == nil {
		return errors.New("缺少基线任务管理请求")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return errors.New("基线任务管理需要显式的数据目录")
	}
	// Resolving a relative path would consult the process working directory.
	// The command is offline and explicit, so only an absolute path is allowed.
	if !filepath.IsAbs(cfg.DataDir) {
		return fmt.Errorf("基线任务管理需要绝对数据目录：%s", cfg.DataDir)
	}

	req := cfg.BaselineAdmin
	var payload any
	switch req.Action {
	case BaselineAdminList:
		if req.LineageID != "" || req.ExpectedCheckpointID != "" ||
			req.ExpectedLedgerFingerprint != "" || req.ExpectedTaskSHA256 != "" {
			return errors.New("列出基线任务时不能提供丢弃期望值")
		}
		views, err := runnerengine.OfflineBaselineTasks(ctx, cfg.DataDir)
		if err != nil {
			return err
		}
		payload = views
	case BaselineAdminDiscard:
		if err := validateBaselineAdminDiscard(req); err != nil {
			return err
		}
		result, err := runnerengine.OfflineDiscardBaselineTask(ctx, cfg.DataDir,
			req.LineageID, req.ExpectedCheckpointID,
			req.ExpectedLedgerFingerprint, req.ExpectedTaskSHA256)
		if err != nil {
			return err
		}
		payload = result
	default:
		return fmt.Errorf("未知基线任务操作：%q", req.Action)
	}
	return writeBaselineAdminJSON(cfg.Output, payload)
}

// validateBaselineAdminDiscard requires every expected value before the API is
// called. An incomplete request is an error, never an implicit discard.
func validateBaselineAdminDiscard(req *BaselineAdminRequest) error {
	switch {
	case strings.TrimSpace(req.LineageID) == "":
		return errors.New("丢弃基线任务需要租约标识")
	case strings.TrimSpace(req.ExpectedCheckpointID) == "":
		return errors.New("丢弃基线任务需要期望检查点标识")
	case strings.TrimSpace(req.ExpectedLedgerFingerprint) == "":
		return errors.New("丢弃基线任务需要期望游标指纹")
	case req.ExpectedLedgerFingerprint != baselineAbsentLedger && !lineage.ValidHash(req.ExpectedLedgerFingerprint):
		return errors.New("期望游标指纹必须是 SHA-256 摘要或 absent")
	case !lineage.ValidHash(req.ExpectedTaskSHA256):
		return errors.New("期望任务摘要必须是 SHA-256 摘要")
	}
	return nil
}

// writeBaselineAdminJSON writes one indented JSON value. Nil output means
// stdout, matching every other offline report.
func writeBaselineAdminJSON(out io.Writer, payload any) error {
	if out == nil {
		out = os.Stdout
	}
	body, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(body))
	return err
}
