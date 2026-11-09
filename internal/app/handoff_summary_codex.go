package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
)

// handoffSummaryCodex is the app-server surface the Codex source summarizer
// needs: capability probing before any stop and a resumed, read-only turn that
// answers with the six-section summary.
type handoffSummaryCodex interface {
	Probe(ctx context.Context, cwd string) (appserver.Capabilities, error)
	ResumeTurn(ctx context.Context, req appserver.ResumeTurnRequest) (appserver.ResumeTurnResult, error)
}

// codexSummarizer restores a local source cut into a throwaway CODEX_HOME and
// resumes the native thread there. The app-server runs one read-only,
// no-approval turn with the summary skill in the prompt. It never writes to the
// source home or workspace.
type codexSummarizer struct {
	dataDir    string
	codexBin   string
	codexHome  string
	engine     *agentstate.Engine
	upload     handoffSummaryUploader
	token      func() (string, bool)
	environ    func() []string
	skill      func() []byte
	timeout    time.Duration
	maxOutput  int64
	newClient  func(home string) (handoffSummaryCodex, error)
	probeAgent func(ctx context.Context, agent, bin, home string) (agentstate.Target, error)
}

var _ handoffengine.Summarizer = (*codexSummarizer)(nil)

// Agent names the source Agent this adapter can summarize.
func (s *codexSummarizer) Agent() string { return codex.CodexAgent }

// Probe verifies the source device's Codex CLI, login and app-server protocol
// before the source session is stopped.
func (s *codexSummarizer) Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	cwd := strings.TrimSpace(task.Handoff.SourceCWD)
	if cwd == "" {
		return failedPreflight("源会话缺少工作目录，无法检查 Codex app-server")
	}
	probe := s.probeAgent
	if probe == nil {
		probe = s.stateEngine().ProbeTargetFor
	}
	target, err := probe(ctx, codex.CodexAgent, s.codexBin, s.codexHome)
	if err != nil {
		return failedPreflight("无法读取源设备 Codex 状态：" + err.Error())
	}
	if target.AgentVersion == "" {
		return failedPreflight("源设备未安装 Codex 或版本不可读")
	}
	if !target.AuthReady {
		message := strings.TrimSpace(target.AuthDetail)
		if message == "" {
			message = "源设备 Codex 未登录"
		}
		return failedPreflight(message)
	}
	client, err := s.client(s.codexHome)
	if err != nil {
		return failedPreflight("无法启动 Codex app-server 能力探测：" + err.Error())
	}
	if _, err := client.Probe(ctx, cwd); err != nil {
		return failedPreflight("源设备 Codex 版本或 app-server 协议不受支持：" + err.Error())
	}
	return handoffengine.PreflightOutcome{Passed: true}
}

// Summarize runs one summary attempt against task.Handoff.CutID. Regeneration
// reuses the same local snapshot even after the attempt counter advances.
func (s *codexSummarizer) Summarize(ctx context.Context, task handoffengine.Task) (handoff.Summary, error) {
	record := task.Handoff
	token, ok := s.tokenValue()
	if !ok {
		return handoff.Summary{}, errors.New("设备尚未配对，无法上传摘要")
	}
	if s.upload == nil {
		return handoff.Summary{}, errors.New("摘要上传端口未配置")
	}
	if s.engine == nil {
		return handoff.Summary{}, errors.New("原生状态引擎未配置")
	}
	cutDir, manifest, err := readSummaryCut(s.dataDir, s.stateEngine(), record)
	if err != nil {
		return handoff.Summary{}, err
	}
	if manifest.Agent != codex.CodexAgent {
		return handoff.Summary{}, fmt.Errorf("%w：Codex 摘要适配器收到了 %q 源切点", handoff.ErrSummaryInvalid, manifest.Agent)
	}
	sourceCWD, err := summarySourceCWD(record, manifest)
	if err != nil {
		return handoff.Summary{}, err
	}

	home, cleanup, err := isolatedSummaryHome(s.dataDir, "codex-home-")
	if err != nil {
		return handoff.Summary{}, err
	}
	defer cleanup()
	if err := restoreSummaryCut(ctx, s.stateEngine(), cutDir, manifest, home, sourceCWD); err != nil {
		return handoff.Summary{}, err
	}
	// The native-state package excludes credentials and provider settings. The
	// summary turn still needs to authenticate, so seed the isolated home from
	// this device's real Codex home. Nothing leaves the device.
	if err := seedCodexSummaryHome(s.codexHome, home); err != nil {
		return handoff.Summary{}, err
	}
	userMessages, err := codexSourceUserMessages(home, manifest.NativeSessionID)
	if err != nil {
		return handoff.Summary{}, fmt.Errorf("%w：无法读取源会话用户消息：%v", handoff.ErrSummaryInvalid, err)
	}

	client, err := s.client(home)
	if err != nil {
		return handoff.Summary{}, fmt.Errorf("无法启动摘要用 Codex app-server：%w", err)
	}
	skill := s.skillDocument()
	result, err := client.ResumeTurn(ctx, appserver.ResumeTurnRequest{
		ThreadID:    manifest.NativeSessionID,
		CWD:         sourceCWD,
		Message:     summaryPrompt(skill),
		TurnTimeout: s.timeoutValue(),
	})
	if ctx.Err() != nil {
		return handoff.Summary{}, ctx.Err()
	}
	if err != nil {
		return handoff.Summary{}, mapCodexSummaryError(err)
	}
	body := result.Text
	if strings.TrimSpace(body) == "" {
		return handoff.Summary{}, handoffengine.ErrSummarizeEmpty
	}
	limit := s.maxOutput
	if limit <= 0 {
		limit = handoffSummaryMaxOutput
	}
	if int64(len(body)) > limit {
		return handoff.Summary{}, fmt.Errorf("%w：超过 %d 字节", handoffengine.ErrSummarizeOutputLimit, limit)
	}
	return finalizeSummary(ctx, s.uploader(), token, record, body, userMessages, s.environment(), skill)
}

func (s *codexSummarizer) client(home string) (handoffSummaryCodex, error) {
	if s.newClient != nil {
		return s.newClient(home)
	}
	return appserver.New(appserver.Config{
		Binary: s.codexBin,
		Home:   home,
		Env:    os.Environ(),
	})
}

func (s *codexSummarizer) tokenValue() (string, bool) {
	if s.token == nil {
		return "", false
	}
	return s.token()
}

func (s *codexSummarizer) environment() []string {
	if s.environ == nil {
		return os.Environ()
	}
	return s.environ()
}

func (s *codexSummarizer) skillDocument() []byte {
	if s.skill == nil {
		return handoff.SummarySkillDocument()
	}
	return s.skill()
}

func (s *codexSummarizer) stateEngine() *agentstate.Engine {
	return s.engine
}

func (s *codexSummarizer) uploader() handoffSummaryUploader {
	return s.upload
}

func (s *codexSummarizer) timeoutValue() time.Duration {
	if s.timeout <= 0 {
		return handoffSummaryTimeout
	}
	return s.timeout
}

// mapCodexSummaryError maps app-server failures onto the fixed summary failure
// codes. Start failures stay transient so the next poll retries; a timeout
// without assistant text is a summary timeout; protocol and safety failures
// mean the body could not be produced.
func mapCodexSummaryError(err error) error {
	switch {
	case errors.Is(err, appserver.ErrTimeout):
		return fmt.Errorf("%w：%v", handoffengine.ErrSummarizeTimeout, err)
	case errors.Is(err, appserver.ErrOutputLimit):
		return fmt.Errorf("%w：%v", handoffengine.ErrSummarizeOutputLimit, err)
	case errors.Is(err, appserver.ErrStart):
		return err
	default:
		return fmt.Errorf("%w：%v", handoff.ErrSummaryInvalid, err)
	}
}

// seedCodexSummaryHome copies the local auth and provider configuration into
// the isolated CODEX_HOME. The native-state export deliberately excludes them,
// but the resumed turn cannot run without them. A missing file is not an error:
// API-key-only environments may have no auth file.
func seedCodexSummaryHome(explicit, isolated string) error {
	source, err := codex.State{}.ResolveHome(explicit)
	if err != nil {
		return fmt.Errorf("无法确定本机 Codex home：%w", err)
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	isolated, err = filepath.Abs(isolated)
	if err != nil {
		return err
	}
	if samePath(source, isolated) {
		return nil
	}
	for _, name := range []string{"auth.json", "config.toml"} {
		from := filepath.Join(source, name)
		info, statErr := os.Lstat(from)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return fmt.Errorf("无法读取本机 Codex %s：%w", name, statErr)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		data, readErr := os.ReadFile(from)
		if readErr != nil {
			return fmt.Errorf("无法读取本机 Codex %s：%w", name, readErr)
		}
		if writeErr := os.WriteFile(filepath.Join(isolated, name), data, 0o600); writeErr != nil {
			return fmt.Errorf("无法写入隔离 Codex home：%w", writeErr)
		}
	}
	return nil
}

// codexSourceUserMessages extracts every genuine user message from the native
// transcript restored into the isolated home. Synthetic environment and
// command records are not user messages and must not be required in the
// summary's "all user messages" section.
func codexSourceUserMessages(home, sessionID string) ([]string, error) {
	root := filepath.Join(home, "sessions")
	transcriptPath := ""
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return statErr
		}
		inspected, _, inspectErr := (codex.Transcript{}).Inspect(path, info.Size())
		if inspectErr == nil && inspected.ID == sessionID {
			transcriptPath = path
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if transcriptPath == "" {
		return nil, errors.New("找不到源原生会话文件")
	}
	file, err := os.Open(transcriptPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	adapter := codex.Transcript{}
	reader := bufio.NewReaderSize(file, 64<<10)
	messages := make([]string, 0, 16)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			decoded, _ := adapter.Decode(line)
			for _, message := range decoded {
				if message.Role != "user" || strings.TrimSpace(message.Text) == "" {
					continue
				}
				if handoff.IsPlatformPreamble(message.Text) {
					continue
				}
				messages = append(messages, message.Text)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	return messages, nil
}
