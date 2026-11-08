package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/execution"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/transport/hubclient"
)

// handoffRunner bridges the device-side handoff engine to the Runner's Hub
// client, managed-session stop and local native state. It is the only place
// where those capabilities meet; handoffengine sees ports only.
type handoffRunner struct {
	dataDir    string
	client     *hubclient.ControlClient
	engine     *agentstate.Engine
	codexBin   string
	codexHome  string
	claudeBin  string
	claudeHome string
	stop       *runnerengine.HandoffBridge
	// ready closes after the Runner completed its first protocol step and
	// bound the stop capability. Before that, assignments are not actionable.
	ready <-chan struct{}
}

func (h *handoffRunner) isReady() bool {
	if h.ready == nil {
		return true
	}
	select {
	case <-h.ready:
		return true
	default:
		return false
	}
}

func (h *handoffRunner) token() (string, bool) {
	identity, err := runner.Load(h.dataDir)
	if err != nil || identity.Token == "" {
		return "", false
	}
	return identity.Token, true
}

// Assigned pulls this device's active handoff work. An unpaired Runner has no
// work yet; the next poll succeeds once pairing completes.
func (h *handoffRunner) Assigned(ctx context.Context) ([]handoffengine.Task, error) {
	if !h.isReady() {
		return nil, nil
	}
	token, ok := h.token()
	if !ok {
		return nil, nil
	}
	assignments, err := h.client.HandoffAssignments(ctx, token)
	if err != nil {
		return nil, err
	}
	tasks := make([]handoffengine.Task, 0, len(assignments))
	for _, assignment := range assignments {
		tasks = append(tasks, handoffengine.Task{Handoff: assignment.Handoff, Roles: assignment.Roles})
	}
	return tasks, nil
}

func (h *handoffRunner) ReportPreflight(ctx context.Context, task handoffengine.Task, report handoff.PreflightReport) (handoff.Record, error) {
	token, ok := h.token()
	if !ok {
		return handoff.Record{}, errors.New("设备尚未配对，无法上报预检")
	}
	return h.client.ReportHandoffPreflight(ctx, token, task.Handoff.ID, report)
}

func (h *handoffRunner) ReportStop(ctx context.Context, task handoffengine.Task, report handoff.StopReport) (handoff.Record, error) {
	token, ok := h.token()
	if !ok {
		return handoff.Record{}, errors.New("设备尚未配对，无法上报停止结果")
	}
	return h.client.ReportHandoffStop(ctx, token, task.Handoff.ID, report)
}

func (h *handoffRunner) ReportSummary(ctx context.Context, task handoffengine.Task, report handoff.SummaryReport) (handoff.Record, error) {
	token, ok := h.token()
	if !ok {
		return handoff.Record{}, errors.New("设备尚未配对，无法上报摘要结果")
	}
	return h.client.ReportHandoffSummary(ctx, token, task.Handoff.ID, report)
}

// PreflightSource verifies the source workspace, normalized repository, commit
// and that no queued input is still unconfirmed.
func (h *handoffRunner) PreflightSource(ctx context.Context, task handoffengine.Task) (handoffengine.PreflightOutcome, error) {
	record := task.Handoff
	if strings.TrimSpace(record.SourceCWD) == "" {
		return failedPreflight("源会话缺少工作目录，无法预检"), nil
	}
	workspace := gitmeta.ProbeDirectory(ctx, record.SourceDeviceID, record.SourceCWD)
	if outcome, ok := checkWorkspace(workspace); !ok {
		return outcome, nil
	}
	token, ok := h.token()
	if !ok {
		return handoffengine.PreflightOutcome{}, errors.New("设备尚未配对，无法检查未确认输入")
	}
	executions, err := h.client.Executions(ctx, token)
	if err != nil {
		return handoffengine.PreflightOutcome{}, fmt.Errorf("无法检查未确认输入：%w", err)
	}
	if reason := execution.UnconfirmedInputReason(executions, record.SourceLineageID); reason != "" {
		return failedPreflight(reason), nil
	}
	return handoffengine.PreflightOutcome{Passed: true, RepoKey: workspace.RepoKey, Commit: workspace.HeadSHA}, nil
}

// PreflightTarget verifies the target Agent is installed and logged in, and
// that the target workspace is the same repository and commit and is clean.
func (h *handoffRunner) PreflightTarget(ctx context.Context, task handoffengine.Task) (handoffengine.PreflightOutcome, error) {
	record := task.Handoff
	if strings.TrimSpace(record.TargetCwd) == "" {
		return failedPreflight("目标工作目录为空"), nil
	}
	bin, home := h.codexBin, h.codexHome
	switch record.TargetAgent {
	case "codex":
	case "claude":
		bin, home = h.claudeBin, h.claudeHome
	default:
		return failedPreflight("不支持的目标 Agent：" + record.TargetAgent), nil
	}
	target, err := h.engine.ProbeTargetFor(ctx, record.TargetAgent, bin, home)
	if err != nil {
		return handoffengine.PreflightOutcome{}, err
	}
	if target.AgentVersion == "" {
		return failedPreflight("目标 Agent 未安装或版本不可读"), nil
	}
	if !target.AuthReady {
		message := strings.TrimSpace(target.AuthDetail)
		if message == "" {
			message = "目标 Agent 未登录"
		}
		return failedPreflight(message), nil
	}
	workspace := gitmeta.ProbeDirectory(ctx, record.TargetDeviceID, record.TargetCwd)
	if outcome, ok := checkWorkspace(workspace); !ok {
		return outcome, nil
	}
	if record.SourceRepoKey != "" && workspace.RepoKey != record.SourceRepoKey {
		return failedPreflight("目标工作区仓库与源不一致"), nil
	}
	if record.SourceCommit != "" && workspace.HeadSHA != record.SourceCommit {
		return failedPreflight("目标工作区提交与源不一致"), nil
	}
	return handoffengine.PreflightOutcome{Passed: true}, nil
}

func checkWorkspace(workspace sessions.RepoWorkspace) (handoffengine.PreflightOutcome, bool) {
	switch {
	case !workspace.IsGit:
		return failedPreflight("工作区不是 Git 仓库"), false
	case !workspace.StatusKnown:
		return failedPreflight("无法确认工作区状态"), false
	case !workspace.Clean:
		return failedPreflight("工作区有未提交修改"), false
	case workspace.HeadSHA == "":
		return failedPreflight("工作区没有可用的提交"), false
	case workspace.RepoKey == "":
		return failedPreflight("无法归一工作区仓库"), false
	default:
		return handoffengine.PreflightOutcome{}, true
	}
}

func failedPreflight(message string) handoffengine.PreflightOutcome {
	return handoffengine.PreflightOutcome{Passed: false, Message: message}
}

// Stop stops the managed source run through the same evidence path as a
// same-agent handoff and returns the native identity for the local cut.
func (h *handoffRunner) Stop(ctx context.Context, task handoffengine.Task) (handoffengine.StopResult, error) {
	if h.stop == nil {
		return handoffengine.StopResult{}, runnerengine.ErrHandoffUnavailable
	}
	stopped, err := h.stop.StopForHandoff(ctx, task.Handoff.SourceLineageID)
	if errors.Is(err, runnerengine.ErrHandoffUnavailable) {
		return handoffengine.StopResult{}, handoffengine.ErrNotReady
	}
	if err != nil {
		return handoffengine.StopResult{}, err
	}
	return handoffengine.StopResult{
		Evidence: handoff.StopEvidence{
			Supervisor:       stopped.Supervisor,
			InputClosed:      stopped.InputClosed,
			ActiveProcesses:  stopped.ActiveProcesses,
			FinalHistoryHead: stopped.FinalHistoryHead,
			ExitError:        stopped.ExitError,
		},
		Session: handoffengine.SourceSession{
			Agent:     stopped.Session.Agent,
			ID:        stopped.Session.ID,
			NativeKey: stopped.Session.Key,
			CWD:       stopped.Session.CWD,
			Home:      stopped.Session.Home,
			File:      stopped.Session.File,
		},
		CopyID: stopped.CopyID,
	}, nil
}

// handoffSnapshotter writes a digest-addressed native snapshot under the local
// data directory. Nothing is uploaded: the CAS is for summaries only.
type handoffSnapshotter struct {
	dataDir string
	engine  *agentstate.Engine
}

func (h *handoffSnapshotter) Snapshot(ctx context.Context, task handoffengine.Task, stopped handoffengine.StopResult) (handoff.SourceCut, error) {
	source := stopped.Session
	if source.Agent == "" || source.ID == "" || source.File == "" || source.Home == "" {
		return handoff.SourceCut{}, errors.New("原生会话身份不完整，无法生成快照")
	}
	key := source.NativeKey
	if key == "" {
		key = sessions.Key(source.Agent, source.ID)
	}
	session := sessions.Session{
		Key: key, ID: source.ID, Agent: source.Agent,
		CWD: source.CWD, File: source.File, Home: source.Home,
	}
	root := filepath.Join(h.dataDir, "handoff-cuts")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return handoff.SourceCut{}, fmt.Errorf("无法创建本地切点目录：%w", err)
	}
	temp, err := os.MkdirTemp(root, ".cut-*")
	if err != nil {
		return handoff.SourceCut{}, fmt.Errorf("无法创建本地切点临时目录：%w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(temp)
		}
	}()
	upload := func(ctx context.Context, path, kind string) (string, error) {
		digest, err := agentstate.HashFile(path)
		if err != nil {
			return "", err
		}
		if kind == agentstate.KindManifest {
			return digest, copyFile(path, filepath.Join(temp, "manifest.json"))
		}
		return digest, copyFile(path, filepath.Join(temp, "objects", digest))
	}
	result, err := h.engine.Export(ctx, session, upload)
	if err != nil {
		return handoff.SourceCut{}, err
	}
	meta := map[string]any{
		"handoffId":       task.Handoff.ID,
		"cutId":           result.ManifestSHA256,
		"sourceHead":      stopped.Evidence.FinalHistoryHead,
		"sourceAdapter":   result.Manifest.CLIVersion,
		"sourceAgent":     session.Agent,
		"nativeSessionId": session.ID,
		"manifestBytes":   len(result.ManifestJSON),
		"manifestSHA256":  result.ManifestSHA256,
		"sourceDeviceId":  task.Handoff.SourceDeviceID,
		"sourceCopyId":    stopped.CopyID,
	}
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return handoff.SourceCut{}, err
	}
	if err := copyBytes(raw, filepath.Join(temp, "cut.json")); err != nil {
		return handoff.SourceCut{}, err
	}
	destination := filepath.Join(root, snapshotDirName(task.Handoff.ID, task.Handoff.Attempt))
	_ = os.RemoveAll(destination)
	if err := os.Rename(temp, destination); err != nil {
		return handoff.SourceCut{}, fmt.Errorf("无法落盘本地切点：%w", err)
	}
	cleanup = false
	return handoff.SourceCut{
		CutID:                result.ManifestSHA256,
		SourceHead:           stopped.Evidence.FinalHistoryHead,
		SourceAdapterVersion: result.Manifest.CLIVersion,
		SourceCopyID:         stopped.CopyID,
		SourceDeviceID:       task.Handoff.SourceDeviceID,
	}, nil
}

func snapshotDirName(handoffID string, attempt int) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, handoffID)
	if clean == "" {
		clean = "handoff"
	}
	return clean + "-" + strconv.Itoa(attempt)
}

func copyFile(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyReader(in, destination)
}

func copyBytes(data []byte, destination string) error {
	return copyReader(strings.NewReader(string(data)), destination)
}

func copyReader(reader io.Reader, destination string) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, reader); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
