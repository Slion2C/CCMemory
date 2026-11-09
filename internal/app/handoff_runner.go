package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agentrepo/internal/agentstate"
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
	dataDir string
	client  *hubclient.ControlClient
	engine  *agentstate.Engine
	stop    *runnerengine.HandoffBridge
	// adapters dispatches summaries and target creation by Agent. It is the
	// only Agent lookup in the device path.
	adapters *handoffAdapters
	// ready closes after the Runner completed its first protocol step and
	// bound the stop capability. Before that, assignments are not actionable.
	ready <-chan struct{}
	// summary is a test seam. Production leaves it nil and uses the Hub client.
	summary func(ctx context.Context, token, id string) (handoff.SummaryContent, error)
	// reportTarget is a test seam. Production leaves it nil and uses the Hub
	// client.
	reportTarget func(ctx context.Context, token, id string, report handoff.TargetReport) (handoff.Record, error)
}

// Summarize delegates to the source Agent's summary adapter.
func (h *handoffRunner) Summarize(ctx context.Context, task handoffengine.Task) (handoff.Summary, error) {
	if h.adapters == nil {
		return handoff.Summary{}, errors.New("交接摘要适配器未配置")
	}
	return h.adapters.Summarize(ctx, task)
}

// CreateTarget delegates to the target Agent's creation adapter.
func (h *handoffRunner) CreateTarget(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error) {
	if h.adapters == nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标 Agent 适配器未配置", handoffengine.ErrTargetUnavailable)
	}
	return h.adapters.CreateTarget(ctx, task)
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
	// Terminal handoffs disappear from the assignment feed, so the source
	// device proactively removes their local cut snapshots. Failures are
	// transient and must never block the assignment poll.
	if h.client != nil {
		if err := cleanupHandoffCuts(ctx, h.dataDir, func(ctx context.Context, id string) (handoff.Record, error) {
			return h.client.Handoff(ctx, token, id)
		}); err != nil {
			log.Printf("清理交接本地切点失败：%v", err)
		}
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

func (h *handoffRunner) ReportTarget(ctx context.Context, task handoffengine.Task, report handoff.TargetReport) (handoff.Record, error) {
	token, ok := h.token()
	if !ok {
		return handoff.Record{}, errors.New("设备尚未配对，无法上报目标会话")
	}
	record, err := h.reportTargetValue(ctx, token, task.Handoff.ID, report)
	// Only a report the Hub accepted and that carries a thread identity records
	// that identity. A failed report without a thread (for example
	// target_unavailable) leaves the Hub unable to resume this session, so the
	// local receipt must survive the next poll.
	if err == nil && report.ThreadID != "" {
		clearTargetReceipt(h.dataDir, task.Handoff)
	}
	return record, err
}

func (h *handoffRunner) reportTargetValue(ctx context.Context, token, id string, report handoff.TargetReport) (handoff.Record, error) {
	if h.reportTarget != nil {
		return h.reportTarget(ctx, token, id, report)
	}
	if h.client == nil {
		return handoff.Record{}, errors.New("Hub 客户端未配置，无法上报目标会话")
	}
	return h.client.ReportHandoffTarget(ctx, token, id, report)
}

func (h *handoffRunner) summaryContent(ctx context.Context, token, id string) (handoff.SummaryContent, error) {
	if h.summary != nil {
		return h.summary(ctx, token, id)
	}
	return h.client.HandoffSummary(ctx, token, id)
}

// PreflightSource verifies the source workspace, normalized repository, commit
// and that no queued input is still unconfirmed.
func (h *handoffRunner) PreflightSource(ctx context.Context, task handoffengine.Task) (handoffengine.PreflightOutcome, error) {
	record := task.Handoff
	if strings.TrimSpace(record.SourceCWD) == "" {
		return failedPreflight("源会话缺少工作目录，无法预检"), nil
	}
	workspace := gitmeta.ProbeDirectory(ctx, record.SourceDeviceID, record.SourceCWD)
	if outcome, ok := handoffengine.CheckWorkspace(handoffengine.Workspace{
		IsGit:       workspace.IsGit,
		StatusKnown: workspace.StatusKnown,
		Clean:       workspace.Clean,
		HeadSHA:     workspace.HeadSHA,
		TreeSHA:     workspace.TreeSHA,
		RepoKey:     workspace.RepoKey,
	}); !ok {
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
	inputs := make([]handoffengine.ExecutionInput, 0, len(executions))
	for _, execution := range executions {
		states := make([]string, 0, len(execution.Inputs))
		for _, input := range execution.Inputs {
			states = append(states, input.State)
		}
		inputs = append(inputs, handoffengine.ExecutionInput{
			Key:         execution.Key,
			InputHolder: execution.InputHolder,
			InputStates: states,
		})
	}
	if reason := handoffengine.UnconfirmedInputReason(inputs, record.SourceLineageID); reason != "" {
		return failedPreflight(reason), nil
	}
	// Verify the source Agent's summary capability before the source session is
	// stopped. An unknown source Agent also fails here, before any destructive
	// step.
	if h.adapters == nil {
		return failedPreflight("源 Agent 摘要适配器未配置"), nil
	}
	if outcome := h.adapters.ProbeSource(ctx, task); !outcome.Passed {
		return outcome, nil
	}
	return handoffengine.PreflightOutcome{Passed: true, RepoKey: workspace.RepoKey, Commit: workspace.HeadSHA, TreeSHA: workspace.TreeSHA}, nil
}

// PreflightTarget verifies the target Agent is installed and logged in, and
// that the target workspace has the same repository/code tree and is clean.
func (h *handoffRunner) PreflightTarget(ctx context.Context, task handoffengine.Task) (handoffengine.PreflightOutcome, error) {
	record := task.Handoff
	if strings.TrimSpace(record.TargetCwd) == "" {
		return failedPreflight("目标工作目录为空"), nil
	}
	// Verify the target Agent's capability before the source is stopped. An
	// unknown target Agent fails here instead of reaching the irreversible
	// creation with a stale record.
	if h.adapters == nil {
		return failedPreflight("目标 Agent 适配器未配置"), nil
	}
	if outcome := h.adapters.ProbeTarget(ctx, task); !outcome.Passed {
		return outcome, nil
	}
	workspace := gitmeta.ProbeDirectory(ctx, record.TargetDeviceID, record.TargetCwd)
	if outcome, ok := handoffengine.CheckTargetWorkspace(handoffengine.Workspace{
		IsGit:       workspace.IsGit,
		StatusKnown: workspace.StatusKnown,
		Clean:       workspace.Clean,
		HeadSHA:     workspace.HeadSHA,
		TreeSHA:     workspace.TreeSHA,
		RepoKey:     workspace.RepoKey,
	}, record.SourceRepoKey, record.SourceCommit, record.SourceTreeSHA); !ok {
		return outcome, nil
	}
	return handoffengine.PreflightOutcome{Passed: true}, nil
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
	return snapshotBaseName(handoffID) + "-" + strconv.Itoa(attempt)
}

// snapshotBaseName is the safe filesystem stem shared by cut directories and
// target receipts. A trailing "-<attempt>" distinguishes retries.
func snapshotBaseName(handoffID string) string {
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
	return clean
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
