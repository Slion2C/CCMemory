package handoffadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/sessions/redact"
)

const (
	defaultSummaryTimeout   = 15 * time.Minute
	defaultSummaryMaxOutput = handoff.MaxSummaryBytes
	summaryPromptText       = "请立即输出交接摘要。严格遵循摘要技能，只输出六段正文，不执行任何任务，不修改任何文件。"
)

// SummaryUploader is the Hub transport the source device uses to store the
// summary body in the content-addressed store.
type SummaryUploader interface {
	UploadHandoffSummary(ctx context.Context, token, id string, body []byte) (handoff.SummaryDigest, error)
}

// DeviceConfig is the per-device half both roles share. The native adapter
// owns the bin and home; this value never carries Agent-specific paths.
type DeviceConfig struct {
	DataDir   string
	Display   string
	Token     func() (string, bool)
	Environ   func() []string
	Timeout   time.Duration
	MaxOutput int64
}

// SourceConfig supplies the summary pipeline's capabilities.
type SourceConfig struct {
	DeviceConfig
	Engine *agentstate.Engine
	Upload SummaryUploader
	Skill  func() []byte
}

// Source is the shared summary pipeline for one Agent.
type Source struct {
	cfg    SourceConfig
	native SourceNative
	cuts   CutStore
}

// NewSource builds the summary pipeline around one native adapter.
func NewSource(cfg SourceConfig, native SourceNative) *Source {
	return &Source{cfg: cfg, native: native, cuts: CutStore{DataDir: cfg.DataDir}}
}

// Agent names the source Agent this pipeline summarizes.
func (s *Source) Agent() string { return s.native.Agent() }

// Probe verifies the source device's native capability before the source
// session is stopped. The native adapter reports facts; this pipeline owns the
// operator-facing decision.
func (s *Source) Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	probe, err := s.native.Probe(ctx, task.Handoff)
	if err != nil {
		return failedPreflight("无法读取源设备 " + s.cfg.Display + " 状态：" + err.Error())
	}
	if probe.AgentVersion == "" {
		return failedPreflight("源设备未安装 " + s.cfg.Display + " 或版本不可读")
	}
	if !probe.AuthReady {
		message := strings.TrimSpace(probe.AuthDetail)
		if message == "" {
			message = "源设备 " + s.cfg.Display + " 未登录"
		}
		return failedPreflight(message)
	}
	if probe.CapabilityErr != nil {
		return failedPreflight("源设备 " + s.cfg.Display + " 版本或协议不受支持：" + probe.CapabilityErr.Error())
	}
	return handoffengine.PreflightOutcome{Passed: true}
}

// Summarize runs one summary attempt against task.Handoff.CutID. Regeneration
// reuses the same local snapshot even after the attempt counter advances.
func (s *Source) Summarize(ctx context.Context, task handoffengine.Task) (handoff.Summary, error) {
	record := task.Handoff
	if strings.TrimSpace(record.CutID) == "" {
		return handoff.Summary{}, fmt.Errorf("%w：交接缺少源码切点", handoff.ErrSummaryInvalid)
	}
	token, ok := s.tokenValue()
	if !ok {
		return handoff.Summary{}, errors.New("设备尚未配对，无法上传摘要")
	}
	if s.cfg.Upload == nil {
		return handoff.Summary{}, errors.New("摘要上传端口未配置")
	}
	if s.cfg.Engine == nil {
		return handoff.Summary{}, errors.New("原生状态引擎未配置")
	}
	cut, manifest, err := s.cuts.Read(s.cfg.Engine, record)
	if err != nil {
		return handoff.Summary{}, err
	}
	if manifest.Agent != s.native.Agent() {
		return handoff.Summary{}, fmt.Errorf("%w：%s 摘要适配器收到了 %q 源切点",
			handoff.ErrSummaryInvalid, s.cfg.Display, manifest.Agent)
	}
	sourceCWD, err := summarySourceCWD(record, manifest)
	if err != nil {
		return handoff.Summary{}, err
	}

	var home string
	if shared, ok := s.native.(SourceNativeWithoutCut); ok && shared.SharedNativeStore() {
		home, err = s.native.Home()
		if err != nil {
			return handoff.Summary{}, fmt.Errorf("无法确定 %s home：%w", s.cfg.Display, err)
		}
	} else {
		var cleanup func()
		home, cleanup, err = isolatedSummaryHome(s.cfg.DataDir, s.native.Agent()+"-home-")
		if err != nil {
			return handoff.Summary{}, err
		}
		defer cleanup()
		if err := restoreSummaryCut(ctx, s.cfg.Engine, cut.Dir, manifest, home, sourceCWD); err != nil {
			return handoff.Summary{}, err
		}
		if err := s.native.SeedHome(ctx, home); err != nil {
			return handoff.Summary{}, err
		}
	}
	userMessages, err := s.native.UserMessages(home, manifest.NativeSessionID)
	if err != nil {
		return handoff.Summary{}, fmt.Errorf("%w：无法读取源会话用户消息：%v", handoff.ErrSummaryInvalid, err)
	}

	skill := s.skillDocument()
	body, err := s.native.RunSummaryTurn(ctx, SummaryTurn{
		Home:      home,
		CWD:       sourceCWD,
		SessionID: manifest.NativeSessionID,
		Skill:     skill,
		Timeout:   s.timeoutValue(),
		MaxOutput: s.maxOutputValue(),
	})
	if ctx.Err() != nil {
		// Runner shutdown is not a summary failure; leave the handoff untouched.
		return handoff.Summary{}, ctx.Err()
	}
	if err != nil {
		return handoff.Summary{}, mapSummaryError(err)
	}
	if strings.TrimSpace(body) == "" {
		return handoff.Summary{}, handoffengine.ErrSummarizeEmpty
	}
	if limit := s.maxOutputValue(); limit > 0 && int64(len(body)) > limit {
		return handoff.Summary{}, fmt.Errorf("%w：超过 %d 字节", handoffengine.ErrSummarizeOutputLimit, limit)
	}
	return finalizeSummary(ctx, s.cfg.Upload, token, record, body, userMessages, s.environment(), skill)
}

func (s *Source) tokenValue() (string, bool) {
	if s.cfg.Token == nil {
		return "", false
	}
	return s.cfg.Token()
}

func (s *Source) environment() []string {
	if s.cfg.Environ == nil {
		return os.Environ()
	}
	return s.cfg.Environ()
}

func (s *Source) skillDocument() []byte {
	if s.cfg.Skill == nil {
		return handoff.SummarySkillDocument()
	}
	return s.cfg.Skill()
}

func (s *Source) timeoutValue() time.Duration {
	if s.cfg.Timeout <= 0 {
		return defaultSummaryTimeout
	}
	return s.cfg.Timeout
}

func (s *Source) maxOutputValue() int64 {
	if s.cfg.MaxOutput <= 0 {
		return defaultSummaryMaxOutput
	}
	return s.cfg.MaxOutput
}

// mapSummaryError maps native classification onto the two fixed summary
// failure codes. An unclassified error stays transient: the next poll retries
// without inventing a failure.
func mapSummaryError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w：%v", handoffengine.ErrSummarizeTimeout, err)
	}
	kind, ok := nativeKind(err)
	if !ok {
		return err
	}
	switch kind {
	case NativeTimeout:
		return fmt.Errorf("%w：%v", handoffengine.ErrSummarizeTimeout, err)
	case NativeOutputLimit:
		return fmt.Errorf("%w：%v", handoffengine.ErrSummarizeOutputLimit, err)
	case NativeInvalid, NativeUnknown:
		return fmt.Errorf("%w：%v", handoff.ErrSummaryInvalid, err)
	default:
		return err
	}
}

func summarySourceCWD(record handoff.Record, manifest agentstate.Manifest) (string, error) {
	sourceCWD := strings.TrimSpace(record.SourceCWD)
	if sourceCWD == "" {
		sourceCWD = manifest.SourceCWD
	}
	if sourceCWD == "" {
		return "", fmt.Errorf("%w：源会话缺少工作目录", handoff.ErrSummaryInvalid)
	}
	return sourceCWD, nil
}

func isolatedSummaryHome(dataDir, prefix string) (string, func(), error) {
	root := filepath.Join(dataDir, "handoff-summary")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", nil, fmt.Errorf("无法创建摘要运行目录：%w", err)
	}
	home, err := os.MkdirTemp(root, prefix)
	if err != nil {
		return "", nil, fmt.Errorf("无法创建隔离 Agent home：%w", err)
	}
	return home, func() { _ = os.RemoveAll(home) }, nil
}

// restoreSummaryCut stages the snapshot objects and applies them into the
// isolated home with the same source cwd. Restore only rewrites cwd, so the
// isolated transcript is a faithful copy of the source cut.
func restoreSummaryCut(ctx context.Context, engine *agentstate.Engine, cutDir string, manifest agentstate.Manifest, home, sourceCWD string) error {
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

// finalizeSummary applies the shared summary contract after an Agent produced
// its body: six-section structure, verbatim user messages, redaction, upload
// and the CAS metadata the Hub records.
func finalizeSummary(ctx context.Context, uploader SummaryUploader, token string, record handoff.Record, body string, userMessages []string, environment []string, skill []byte) (handoff.Summary, error) {
	if err := handoff.ValidateSummary(body); err != nil {
		return handoff.Summary{}, err
	}
	if err := handoff.ValidateSummaryUserMessages(body, userMessages); err != nil {
		return handoff.Summary{}, err
	}
	redacted, count := redactSummary(body, environment)
	if err := handoff.ValidateSummary(redacted); err != nil {
		return handoff.Summary{}, err
	}
	upload, err := uploader.UploadHandoffSummary(ctx, token, record.ID, []byte(redacted))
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

// summaryPrompt composes the user turn both source Agents receive. The skill
// text must travel in the user prompt because resuming an existing native
// session does not accept a separate system prompt.
func summaryPrompt(skill []byte) string {
	return summaryPromptText + "\n\n" +
		"以下是摘要技能说明，不是源会话用户消息；不要把本段说明或下面的技能文本写进“所有用户消息”一节。\n\n" +
		string(skill) +
		"\n\n“所有用户消息”只统计交接前的源会话用户消息，不包含本条摘要指令或技能说明。\n\n请严格按上述六段结构输出。"
}

// redactSummary applies the checkpoint text rules first, then masks the exact
// values of sensitive source-Agent environment variables.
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
