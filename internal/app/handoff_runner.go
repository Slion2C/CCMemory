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

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/execution"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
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
	// summary and newCodex are test seams. Production leaves them nil and uses
	// the Hub client and the real app-server client.
	summary  func(ctx context.Context, token, id string) (handoff.SummaryContent, error)
	newCodex func() (handoffTargetCodex, error)
}

// handoffTargetCodex is the one app-server operation target creation needs.
type handoffTargetCodex interface {
	Create(ctx context.Context, req appserver.CreateRequest) (appserver.CreateResult, error)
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
	return h.client.ReportHandoffTarget(ctx, token, task.Handoff.ID, report)
}

// CreateTarget creates the Codex target session through the app-server and
// reads its native transcript. When the handoff already recorded a thread (a
// previous bind failed), it reads that same thread instead of creating a
// second session.
func (h *handoffRunner) CreateTarget(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error) {
	record := task.Handoff
	if record.TargetAgent != "codex" {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：首版仅支持 Codex 目标", handoffengine.ErrTargetUnavailable)
	}
	token, ok := h.token()
	if !ok {
		return handoffengine.TargetCreation{}, handoffengine.ErrNotReady
	}
	home, err := canonicalCodexHome(h.codexHome)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法确定 Codex home：%v", handoffengine.ErrTargetUnavailable, err)
	}
	content, err := h.summaryContent(ctx, token, record.ID)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法下载摘要：%v", handoffengine.ErrTargetUnavailable, err)
	}
	message := handoff.InjectionMessage(record, content.Body)
	if record.TargetThreadID != "" {
		creation, err := h.readTargetTranscript(ctx, record.TargetThreadID, record.TargetNativePath, record.TargetCwd, message, home)
		if err != nil {
			return handoffengine.TargetCreation{}, targetBindError(record.TargetThreadID, record.TargetNativePath, err)
		}
		return creation, nil
	}
	client, err := h.codexClient()
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err)
	}
	result, err := client.Create(ctx, appserver.CreateRequest{CWD: record.TargetCwd, Message: message})
	if err != nil {
		return handoffengine.TargetCreation{}, mapTargetCreateError(result, err)
	}
	if result.ThreadID == "" || result.NativePath == "" || !result.Recovered {
		if result.ThreadID != "" {
			return handoffengine.TargetCreation{}, targetBindError(result.ThreadID, result.NativePath,
				fmt.Errorf("%w：目标会话未证明可恢复，拒绝上报绑定", handoffengine.ErrTargetBindFailed))
		}
		return handoffengine.TargetCreation{}, &handoffengine.TargetCreateError{
			Proof: handoff.TargetCreateProofUnknown,
			Err:   errors.New("目标会话未证明可恢复，且没有可复用的线程身份"),
		}
	}
	creation, err := h.readTargetTranscript(ctx, result.ThreadID, result.NativePath, record.TargetCwd, message, home)
	if err != nil {
		return handoffengine.TargetCreation{}, targetBindError(result.ThreadID, result.NativePath, err)
	}
	return creation, nil
}

// mapTargetCreateError turns an app-server creation error into the proof the
// Hub needs. A returned thread identity always means the thread exists; only a
// failure before thread/start is telemetry-free enough to prove nothing
// started, and a thread/start error without an identity is unknown because the
// server may have created the thread before the response was lost.
func mapTargetCreateError(result appserver.CreateResult, err error) error {
	threadID := result.ThreadID
	nativePath := result.NativePath
	var createErr *appserver.CreateError
	if errors.As(err, &createErr) {
		if createErr.ThreadID != "" {
			threadID = createErr.ThreadID
		}
		if threadID != "" {
			return targetBindError(threadID, nativePath, err)
		}
		proof := handoff.TargetCreateProofUnknown
		switch createErr.Phase {
		case "validate", "start", "initialize":
			proof = handoff.TargetCreateProofNotStarted
		}
		if errors.Is(err, appserver.ErrUnsupported) || errors.Is(err, appserver.ErrStart) {
			return &handoffengine.TargetCreateError{
				Proof: proof,
				Err:   fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err),
			}
		}
		return &handoffengine.TargetCreateError{Proof: proof, Err: err}
	}
	if errors.Is(err, appserver.ErrUnsupported) || errors.Is(err, appserver.ErrStart) {
		return &handoffengine.TargetCreateError{
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err),
		}
	}
	return &handoffengine.TargetCreateError{Proof: handoff.TargetCreateProofUnknown, Err: err}
}

func targetBindError(threadID, nativePath string, err error) error {
	return &handoffengine.TargetCreateError{
		Proof:      handoff.TargetCreateProofThreadExists,
		ThreadID:   threadID,
		NativePath: nativePath,
		Err:        err,
	}
}

// readTargetTranscript parses the new native session with the Codex adapter and
// returns the redacted platform lines the Hub imports.
func (h *handoffRunner) readTargetTranscript(ctx context.Context, threadID, nativePath, cwd, message, home string) (handoffengine.TargetCreation, error) {
	path, err := filepath.Abs(nativePath)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：原生会话路径无效：%v", handoffengine.ErrTargetBindFailed, err)
	}
	file, err := os.Open(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法读取目标原生会话：%v", handoffengine.ErrTargetBindFailed, err)
	}
	defer file.Close()
	transcript, err := lineage.ReadTranscript(ctx, file, codex.Transcript{})
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标会话历史无法解析：%v", handoffengine.ErrTargetBindFailed, err)
	}
	if len(transcript.Lines) == 0 || len(transcript.Heads) == 0 {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标会话没有历史", handoffengine.ErrTargetBindFailed)
	}
	instance, err := fileidentity.ID(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法读取目标文件实例：%v", handoffengine.ErrTargetBindFailed, err)
	}
	// Discovery keys the copy by the native session id in session_meta. Use
	// that id when it is readable so the bound copy is matched rather than
	// imported a second time.
	nativeID := threadID
	if stat, statErr := file.Stat(); statErr == nil {
		if info, _, inspectErr := (codex.Transcript{}).Inspect(path, stat.Size()); inspectErr == nil && info.ID != "" {
			nativeID = info.ID
		}
	}
	return handoffengine.TargetCreation{
		ThreadID:        threadID,
		NativeKey:       sessions.Key("codex", nativeID),
		NativePath:      path,
		HomeID:          home,
		FileInstanceID:  instance,
		CWD:             cwd,
		InjectedMessage: message,
		Lines:           transcript.Lines,
		Head:            transcript.Heads[len(transcript.Heads)-1],
		Recovered:       true,
	}, nil
}

func (h *handoffRunner) summaryContent(ctx context.Context, token, id string) (handoff.SummaryContent, error) {
	if h.summary != nil {
		return h.summary(ctx, token, id)
	}
	return h.client.HandoffSummary(ctx, token, id)
}

func (h *handoffRunner) codexClient() (handoffTargetCodex, error) {
	if h.newCodex != nil {
		return h.newCodex()
	}
	return appserver.New(appserver.Config{Binary: h.codexBin, Home: h.codexHome, Env: os.Environ()})
}

func canonicalCodexHome(explicit string) (string, error) {
	home, err := codex.State{}.ResolveHome(explicit)
	if err != nil {
		return "", err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	return filepath.Abs(home)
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
