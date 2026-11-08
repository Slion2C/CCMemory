package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/command"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/sessions/redact"
)

const (
	handoffSummaryTimeout   = 15 * time.Minute
	handoffSummaryMaxOutput = handoff.MaxSummaryBytes
	handoffSummaryPrompt    = "请立即输出交接摘要。严格遵循摘要技能，只输出六段正文，不执行任何任务，不修改任何文件。"
)

// handoffSummaryUploader is the Hub transport the source device uses to store
// the summary body in the content-addressed store.
type handoffSummaryUploader interface {
	UploadHandoffSummary(ctx context.Context, token, id string, body []byte) (handoff.SummaryDigest, error)
}

// handoffSummarizer restores a local source cut into a throwaway Claude home,
// resumes the native session there in plan mode, validates the six-section
// output, redacts it and uploads the body. It never writes to the source home
// or workspace.
type handoffSummarizer struct {
	dataDir   string
	claudeBin string
	engine    *agentstate.Engine
	upload    handoffSummaryUploader
	token     func() (string, bool)
	environ   func() []string
	skill     func() []byte
	timeout   time.Duration
	maxOutput int64
}

var _ handoffengine.Summarizer = (*handoffSummarizer)(nil)

// Summarize runs one summary attempt against task.Handoff.CutID. Regeneration
// reuses the same local snapshot even after the attempt counter advances.
func (s *handoffSummarizer) Summarize(ctx context.Context, task handoffengine.Task) (handoff.Summary, error) {
	record := task.Handoff
	if strings.TrimSpace(record.CutID) == "" {
		return handoff.Summary{}, fmt.Errorf("%w：交接缺少源码切点", handoff.ErrSummaryInvalid)
	}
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
	cutDir, err := findHandoffCut(s.dataDir, record.ID, record.CutID)
	if err != nil {
		return handoff.Summary{}, err
	}
	manifestPath := filepath.Join(cutDir, "manifest.json")
	digest, err := agentstate.HashFile(manifestPath)
	if err != nil {
		return handoff.Summary{}, fmt.Errorf("无法读取本地切点清单：%w", err)
	}
	if digest != record.CutID {
		return handoff.Summary{}, fmt.Errorf("本地切点清单与交接记录不一致：%s", digest)
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return handoff.Summary{}, fmt.Errorf("无法读取本地切点清单：%w", err)
	}
	manifest, err := s.stateEngine().ReadManifest(raw)
	if err != nil {
		return handoff.Summary{}, fmt.Errorf("本地切点清单无效：%w", err)
	}
	if manifest.Agent != "claude" {
		return handoff.Summary{}, fmt.Errorf("%w：首版仅支持 Claude 源摘要", handoff.ErrSummaryInvalid)
	}
	sourceCWD := strings.TrimSpace(record.SourceCWD)
	if sourceCWD == "" {
		sourceCWD = manifest.SourceCWD
	}
	if sourceCWD == "" {
		return handoff.Summary{}, fmt.Errorf("%w：源会话缺少工作目录", handoff.ErrSummaryInvalid)
	}

	home, cleanup, err := s.isolatedHome()
	if err != nil {
		return handoff.Summary{}, err
	}
	defer cleanup()
	if err := s.restoreCut(ctx, cutDir, manifest, home, sourceCWD); err != nil {
		return handoff.Summary{}, err
	}
	// Validate the platform guarantee the skill alone cannot enforce: every
	// source user message must appear verbatim in the summary.
	userMessages, err := sourceUserMessages(home, manifest.NativeSessionID)
	if err != nil {
		return handoff.Summary{}, fmt.Errorf("%w：无法读取源会话用户消息：%v", handoff.ErrSummaryInvalid, err)
	}

	skill := s.skillDocument()
	body, err := s.runClaude(ctx, home, sourceCWD, manifest.NativeSessionID, skill)
	if err != nil {
		return handoff.Summary{}, err
	}
	if err := handoff.ValidateSummary(body); err != nil {
		return handoff.Summary{}, err
	}
	if err := handoff.ValidateSummaryUserMessages(body, userMessages); err != nil {
		return handoff.Summary{}, err
	}
	redacted, count := redactSummary(body, s.environment())
	if err := handoff.ValidateSummary(redacted); err != nil {
		return handoff.Summary{}, err
	}
	upload, err := s.uploader().UploadHandoffSummary(ctx, token, record.ID, []byte(redacted))
	if err != nil {
		return handoff.Summary{}, fmt.Errorf("无法上传摘要正文：%w", err)
	}
	bytes := int64(len(redacted))
	if upload.SHA256 != "" && upload.SHA256 != handoffDigest(redacted) {
		return handoff.Summary{}, errors.New("Hub 返回的摘要哈希与正文不符")
	}
	if upload.Bytes != 0 && upload.Bytes != bytes {
		return handoff.Summary{}, errors.New("Hub 返回的摘要大小与正文不符")
	}
	return handoff.Summary{
		SHA256:               handoffDigest(redacted),
		Bytes:                bytes,
		TokensEstimated:      handoff.EstimateTokens(bytes),
		SkillVersion:         handoff.SummarySkillVersion(skill),
		RedactionRuleVersion: redact.RuleVersion,
		RedactionCount:       count,
	}, nil
}

func (s *handoffSummarizer) tokenValue() (string, bool) {
	if s.token == nil {
		return "", false
	}
	return s.token()
}

func (s *handoffSummarizer) environment() []string {
	if s.environ == nil {
		return os.Environ()
	}
	return s.environ()
}

func (s *handoffSummarizer) uploader() handoffSummaryUploader {
	return s.upload
}

func (s *handoffSummarizer) skillDocument() []byte {
	if s.skill == nil {
		return handoff.SummarySkillDocument()
	}
	return s.skill()
}

func (s *handoffSummarizer) stateEngine() *agentstate.Engine {
	return s.engine
}

func (s *handoffSummarizer) isolatedHome() (string, func(), error) {
	root := filepath.Join(s.dataDir, "handoff-summary")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", nil, fmt.Errorf("无法创建摘要运行目录：%w", err)
	}
	home, err := os.MkdirTemp(root, "home-")
	if err != nil {
		return "", nil, fmt.Errorf("无法创建隔离 Claude home：%w", err)
	}
	return home, func() { _ = os.RemoveAll(home) }, nil
}

// restoreCut stages the snapshot objects and applies them into the isolated
// home with the same source cwd. Restore only rewrites cwd, so the isolated
// transcript is a faithful copy of the source cut.
func (s *handoffSummarizer) restoreCut(ctx context.Context, cutDir string, manifest agentstate.Manifest, home, sourceCWD string) error {
	engine := s.stateEngine()
	stageRoot := filepath.Join(cutDir, "stage")
	if err := os.MkdirAll(stageRoot, 0o700); err != nil {
		return fmt.Errorf("无法创建切点暂存目录：%w", err)
	}
	staged, err := engine.Stage(ctx, manifest, stageRoot, func(ctx context.Context, digest, dest string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return copyFile(filepath.Join(cutDir, "objects", digest), dest)
	})
	if err != nil {
		return fmt.Errorf("无法暂存本地切点：%w", err)
	}
	defer os.RemoveAll(staged.Root)
	target := agentstate.Target{
		Home:         home,
		CWD:          sourceCWD,
		OS:           runtime.GOOS,
		AgentVersion: manifest.CLIVersion,
		AuthReady:    true,
	}
	plan, err := engine.PlanRestore(manifest, staged, target)
	if err != nil {
		return fmt.Errorf("无法规划隔离恢复：%w", err)
	}
	if err := engine.ApplyRestore(ctx, plan); err != nil {
		return fmt.Errorf("无法恢复隔离原生会话：%w", err)
	}
	return nil
}

// runClaude executes the non-interactive summary. It uses the strongest
// available read-only mode: plan permission mode plus an explicit deny list for
// every mutating tool. The process is killed as a tree on timeout or cancel.
func (s *handoffSummarizer) runClaude(ctx context.Context, home, cwd, sessionID string, skill []byte) (string, error) {
	executable, err := command.Resolve("claude", s.claudeBin)
	if err != nil {
		return "", err
	}
	// Claude Code ignores --append-system-prompt when --resume is used, so the
	// skill contract must travel in the user prompt. Resuming the source cut is
	// still required; a fresh session would lose the history the summary is
	// supposed to describe.
	prompt := handoffSummaryPrompt + "\n\n" +
		"以下是摘要技能说明，不是源会话用户消息；不要把本段说明或下面的技能文本写进“所有用户消息”一节。\n\n" +
		string(skill) +
		"\n\n“所有用户消息”只统计交接前的源会话用户消息，不包含本条摘要指令或技能说明。\n\n请严格按上述六段结构输出。"
	args := []string{
		"--resume", sessionID,
		"--print",
		"--output-format", "text",
		"--permission-mode", "plan",
		"--allowedTools=Read,Grep,Glob,LS",
		"--disallowedTools=Bash,Edit,Write,NotebookEdit",
		prompt,
	}
	bin, argv, err := command.Program(executable, args...)
	if err != nil {
		return "", err
	}
	timeout := s.timeout
	if timeout <= 0 {
		timeout = handoffSummaryTimeout
	}
	limit := s.maxOutput
	if limit <= 0 {
		limit = handoffSummaryMaxOutput
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, argv...)
	cmd.Dir = cwd
	cmd.Env = command.Environment("claude", home, s.environment())
	cmd.Stdin = nil
	cmd.WaitDelay = 5 * time.Second
	configureSummaryCommand(cmd)
	stdout := &cappedBuffer{limit: limit}
	stderr := &cappedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		// Runner shutdown is not a summary failure; leave the handoff untouched.
		return "", ctx.Err()
	}
	if runCtx.Err() != nil {
		return "", fmt.Errorf("%w：%v", handoffengine.ErrSummarizeTimeout, runCtx.Err())
	}
	if stdout.truncated {
		return "", fmt.Errorf("%w：超过 %d 字节", handoffengine.ErrSummarizeOutputLimit, limit)
	}
	body := stdout.String()
	if runErr != nil {
		if strings.TrimSpace(body) == "" {
			return "", handoffengine.ErrSummarizeEmpty
		}
		return "", fmt.Errorf("%w：claude 退出失败：%v；stderr=%s", handoff.ErrSummaryInvalid, runErr, compact(stderr.String()))
	}
	if strings.TrimSpace(body) == "" {
		return "", handoffengine.ErrSummarizeEmpty
	}
	return body, nil
}

// redactSummary applies the checkpoint text rules first, then masks the exact
// values of sensitive source-Agent environment variables. The count records
// both kinds of replacement.
func redactSummary(body string, environment []string) (string, int) {
	before := strings.Count(body, "[REDACTED:")
	cleaned := redact.Text(body)
	count := strings.Count(cleaned, "[REDACTED:") - before
	if count < 0 {
		count = 0
	}
	seen := map[string]bool{}
	for _, entry := range environment {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || len(value) < 4 || !redact.SecretKey(name) || seen[value] {
			continue
		}
		seen[value] = true
		n := strings.Count(cleaned, value)
		if n == 0 {
			continue
		}
		cleaned = strings.ReplaceAll(cleaned, value, "[REDACTED:ENV]")
		count += n
	}
	return cleaned, count
}

// sourceUserMessages extracts every genuine user message from the native
// transcript restored into the isolated home. It reads only the isolated copy,
// never the source home, and skips sub-agent transcripts.
func sourceUserMessages(home, sessionID string) ([]string, error) {
	var transcriptPath string
	root := filepath.Join(home, "projects")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "subagents" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".jsonl") && strings.TrimSuffix(entry.Name(), ".jsonl") == sessionID {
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
	adapter := claude.Transcript{}
	reader := bufio.NewReaderSize(file, 64<<10)
	messages := make([]string, 0, 16)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			decoded, _ := adapter.Decode(line)
			for _, message := range decoded {
				if message.Role == "user" && strings.TrimSpace(message.Text) != "" {
					messages = append(messages, message.Text)
				}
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

// findHandoffCut locates the snapshot directory by cut id, never by attempt.
// Regeneration reuses the earliest directory that still carries the cut.
func findHandoffCut(dataDir, handoffID, cutID string) (string, error) {
	root := filepath.Join(dataDir, "handoff-cuts")
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("无法读取本地切点目录：%w", err)
	}
	prefix := handoffCutPrefix(handoffID) + "-"
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "cut.json"))
		if err != nil {
			continue
		}
		var cut struct {
			HandoffID string `json:"handoffId"`
			CutID     string `json:"cutId"`
		}
		if json.Unmarshal(raw, &cut) != nil {
			continue
		}
		if cut.CutID != cutID {
			continue
		}
		if cut.HandoffID != "" && cut.HandoffID != handoffID {
			continue
		}
		return dir, nil
	}
	return "", fmt.Errorf("找不到源码切点 %s 的本地快照", cutID)
}

func handoffCutPrefix(handoffID string) string {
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

func handoffDigest(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func compact(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 512 {
		return value[:512]
	}
	return value
}

// cappedBuffer keeps the first limit bytes and silently drains the rest, so a
// noisy Agent cannot block on a full pipe.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	room := b.limit - int64(b.buf.Len())
	if int64(len(p)) > room {
		b.truncated = true
		if room > 0 {
			_, _ = b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
