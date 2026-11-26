package agy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	command "agentrepo/internal/agents/command"
	transcript "agentrepo/internal/agents/internal/transcript"
	"agentrepo/internal/platform/safefs"
	sessions "agentrepo/internal/sessions"
)

const (
	maxDerivedToolLen = 64 << 10
	maxNativeLineSize = 16 << 20
)

var (
	dirLocks       sync.Map
	userRequestRe  = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	extraMetaTagRe = regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`)
)

// Transcript understands Antigravity CLI's derived JSONL transcripts and
// materializes them from conversation_summaries.db + native transcript.jsonl.
type Transcript struct{}

var (
	_ sessions.TranscriptAdapter         = Transcript{}
	_ sessions.TranscriptMaterializer    = Transcript{}
	_ sessions.PackageTranscriptRenderer = Transcript{}
)

func (Transcript) Name() string                    { return Agent }
func (Transcript) RootDir(dir string) string       { return dir }
func (Transcript) CLI() command.CLI                { return CLI }
func (Transcript) Titles(string) map[string]string { return nil }

func (Transcript) Match(rel string) bool {
	slash := filepath.ToSlash(rel)
	if strings.Contains(slash, "/") {
		return false
	}
	if !strings.HasSuffix(strings.ToLower(slash), ".jsonl") {
		return false
	}
	stem := strings.TrimSuffix(slash, filepath.Ext(slash))
	return sessions.ValidSessionID(stem)
}

func (Transcript) ResumeArgs(id string) []string {
	if id == "" {
		return nil
	}
	return []string{"--conversation", id}
}

type metaLine struct {
	Kind  string `json:"kind"`
	ID    string `json:"id"`
	CWD   string `json:"cwd,omitempty"`
	Title string `json:"title,omitempty"`
}

type recordLine struct {
	Kind   string          `json:"kind"`
	Record json.RawMessage `json:"record"`
}

type nativeRecord struct {
	StepIndex int    `json:"step_index"`
	Source    string `json:"source"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	Error     string `json:"error"`
	ToolCalls []struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"tool_calls"`
}

// TurnEnded reports whether raw is a derived record line marking a completed
// assistant response with no pending tool calls.
func TurnEnded(raw []byte) bool {
	var env recordLine
	if json.Unmarshal(raw, &env) != nil || env.Kind != "record" {
		return false
	}
	var rec nativeRecord
	if json.Unmarshal(env.Record, &rec) != nil {
		return false
	}
	if rec.Type == "ERROR_MESSAGE" {
		return true
	}
	return rec.Type == "PLANNER_RESPONSE" && (rec.Status == "DONE" || rec.Status == "ERROR") && len(rec.ToolCalls) == 0
}

// DeriveTurnState inspects the tail of a derived transcript to infer turn state.
func (Transcript) DeriveTurnState(tail []byte) sessions.TurnState { return DeriveTurnState(tail) }

// DeriveTurnState infers the coarse activity of the newest turn from tail.
func DeriveTurnState(tail []byte) sessions.TurnState {
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		var env recordLine
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if env.Kind == "meta" {
			return sessions.TurnIdle
		}
		if env.Kind != "record" {
			continue
		}
		var rec nativeRecord
		if json.Unmarshal(env.Record, &rec) != nil {
			continue
		}
		switch rec.Type {
		case "PLANNER_RESPONSE":
			if len(rec.ToolCalls) > 0 {
				return sessions.TurnRunningTool
			}
			if rec.Status == "DONE" || rec.Status == "ERROR" {
				return sessions.TurnIdle
			}
			return sessions.TurnThinking
		case "GENERIC":
			if rec.Status == "RUNNING" {
				return sessions.TurnRunningTool
			}
			return sessions.TurnThinking
		case "USER_INPUT":
			return sessions.TurnThinking
		case "ERROR_MESSAGE", "CHECKPOINT":
			return sessions.TurnIdle
		}
	}
	return sessions.TurnIdle
}

func (Transcript) Inspect(path string, size int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	lines, complete, err := transcript.ReadLines(path, size)
	if err != nil {
		return sessions.TranscriptInfo{}, nil, err
	}
	var info sessions.TranscriptInfo
	rec := transcript.NewRecording()
	if len(lines) == 0 && size > transcript.InspectWindow {
		rec.Oversized("256 KiB")
	}

	var explicitTitle, heuristic string
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var env recordLine
		if err := json.Unmarshal(line, &env); err != nil {
			if i >= complete && i == len(lines)-1 {
				continue
			}
			rec.Problem(err, i+1)
			continue
		}
		switch env.Kind {
		case "meta":
			var m metaLine
			if err := json.Unmarshal(line, &m); err != nil {
				rec.Corrupt(i + 1)
				continue
			}
			if info.ID == "" && m.ID != "" {
				info.ID = m.ID
			}
			if info.CWD == "" && m.CWD != "" {
				info.CWD = m.CWD
			}
			if explicitTitle == "" && m.Title != "" {
				explicitTitle = m.Title
			}
		case "record":
			var nr nativeRecord
			if err := json.Unmarshal(env.Record, &nr); err != nil {
				if i >= complete && i == len(lines)-1 {
					continue
				}
				rec.Problem(err, i+1)
				continue
			}
			if nr.Type == "USER_INPUT" && heuristic == "" {
				text := cleanUserRequestText(nr.Content)
				if transcript.GenuinePrompt(text) {
					heuristic = transcript.ShortTitle(text, 90)
				}
			}
		default:
			rec.Unknown(env.Kind, i+1)
		}
	}
	info.Title = transcript.FirstNonEmpty(explicitTitle, heuristic)
	if info.ID == "" {
		return info, rec.Warnings(), sessions.ErrMissingSessionID
	}
	return info, rec.Warnings(), nil
}

func (Transcript) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	var env recordLine
	if err := json.Unmarshal(line, &env); err != nil {
		return nil, []sessions.Warning{jsonDecodeWarning(err)}
	}
	switch env.Kind {
	case "meta":
		return nil, nil
	case "record":
		return decodeNativeRecord(env.Record)
	default:
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", env.Kind))}
	}
}

func decodeNativeRecord(raw json.RawMessage) ([]sessions.Message, []sessions.Warning) {
	var rec nativeRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, []sessions.Warning{jsonDecodeWarning(err)}
	}

	var msgs []sessions.Message
	switch rec.Type {
	case "USER_INPUT":
		text := cleanUserRequestText(rec.Content)
		if text != "" {
			msgs = append(msgs, sessions.Message{Role: "user", Text: text})
		}
	case "PLANNER_RESPONSE":
		for i, tc := range rec.ToolCalls {
			callID := fmt.Sprintf("step-%d-call-%d", rec.StepIndex, i)
			msgs = append(msgs, sessions.Message{
				Role: "assistant",
				Meta: transcript.ToolCallMeta(callID, tc.Name, tc.Args),
			})
		}
		if strings.TrimSpace(rec.Content) != "" {
			msgs = append(msgs, sessions.Message{Role: "assistant", Text: rec.Content})
		}
	case "GENERIC":
		if rec.Status == "RUNNING" {
			return nil, nil
		}
		isError := rec.Status == "ERROR"
		text := rec.Content
		if isError && rec.Error != "" {
			if text == "" {
				text = rec.Error
			} else {
				text = rec.Error + "\n" + text
			}
		}
		if strings.TrimSpace(text) != "" {
			msgs = append(msgs, sessions.Message{
				Role: "assistant",
				Text: boundText(text, maxDerivedToolLen),
				Meta: transcript.ToolResultMeta("", isError, nil),
			})
		}
	case "CHECKPOINT":
		msgs = append(msgs, sessions.Message{
			Role: "system",
			Text: "对话已压缩",
			Meta: transcript.NoticeMeta("对话已压缩"),
		})
	case "ERROR_MESSAGE":
		text := transcript.FirstNonEmpty(rec.Error, rec.Content)
		if strings.TrimSpace(text) != "" {
			msgs = append(msgs, sessions.Message{
				Role: "assistant",
				Text: boundText(text, maxDerivedToolLen),
				Meta: transcript.ToolResultMeta("", true, nil),
			})
		}
	case "SYSTEM_MESSAGE":
		return nil, nil
	default:
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", rec.Type))}
	}

	if rec.CreatedAt != "" && len(msgs) > 0 {
		transcript.StampTime(msgs, rec.CreatedAt)
	}
	return msgs, nil
}

// cleanUserRequestText strips <USER_REQUEST> and <ADDITIONAL_METADATA> wrappers
// emitted by Antigravity CLI around user prompts.
func cleanUserRequestText(raw string) string {
	if m := userRequestRe.FindStringSubmatch(raw); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	cleaned := extraMetaTagRe.ReplaceAllString(raw, "")
	return strings.TrimSpace(cleaned)
}

// Materialize synchronizes Antigravity CLI's derived transcripts under dir
// against home.
func (t Transcript) Materialize(ctx context.Context, home, dir string) ([]sessions.Warning, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	summaries, err := readSummaryIndex(home)
	if err != nil {
		return nil, err
	}
	dbIDs, err := listConversationDBIDs(home)
	if err != nil {
		return nil, err
	}

	cleanDir := cleanAbsDir(dir)
	mu := lockDir(cleanDir)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return nil, err
	}

	keep := make(map[string]struct{}, len(dbIDs))
	var warnings []sessions.Warning

	for _, id := range dbIDs {
		if err := ctx.Err(); err != nil {
			return warnings, err
		}
		entry, hasSummary := summaries[id]
		if hasSummary && entry.ParentID != "" {
			// Sub-agent conversations are excluded from the session catalog.
			continue
		}
		trPath := nativeTranscriptPath(home, id)
		hasTranscript := fileExistsRegular(trPath)
		if !hasSummary && !hasTranscript {
			// Skip bare DBs unless they have metadata we can resolve.
			if _, _, metaErr := readConversationMetadata(nativeConversationDBPath(home, id)); metaErr != nil {
				continue
			}
		}

		var rawRecords [][]byte
		if hasTranscript {
			rawRecords, err = readCompactJSONLLines(trPath)
			if err != nil {
				warnings = append(warnings, sessions.Warning{
					Detail: fmt.Sprintf("读取 agy 会话 %s 记录失败：%v", id, err),
				})
				continue
			}
		}
		cwd, title := resolveSessionMeta(home, id, entry, hasSummary, rawRecords)

		lines, err := buildDerivedLines(id, cwd, title, rawRecords)
		if err != nil {
			warnings = append(warnings, sessions.Warning{
				Detail: fmt.Sprintf("构建 agy 派生会话 %s 失败：%v", id, err),
			})
			continue
		}
		derivedPath := filepath.Join(cleanDir, id+".jsonl")
		if _, err := transcript.WriteDerived(derivedPath, lines); err != nil {
			warnings = append(warnings, sessions.Warning{
				Detail: fmt.Sprintf("写入 agy 派生会话 %s 失败：%v", id, err),
			})
			continue
		}
		keep[id] = struct{}{}
	}

	if err := removeStaleDerived(cleanDir, t, keep); err != nil {
		return warnings, err
	}
	return warnings, nil
}

// NativeTranscriptPath returns the native JSONL transcript path for id under home.
func NativeTranscriptPath(home, id string) string {
	return nativeTranscriptPath(home, id)
}

// NativeConversationDBPath returns the native SQLite database path for id under home.
func NativeConversationDBPath(home, id string) string {
	return nativeConversationDBPath(home, id)
}

// WriteDerivedSession materializes one session's derived transcript under
// dataDir and returns the derived file path.
func WriteDerivedSession(dataDir, home, id, cwd, title string) (string, error) {
	if dataDir == "" {
		return "", fmt.Errorf("未配置 AgentRepo 数据目录")
	}
	if !sessions.ValidSessionID(id) {
		return "", fmt.Errorf("无效的 agy 会话 ID：%q", id)
	}
	dir := sessions.DerivedRoot(sessions.DerivedBase(dataDir), Agent, home)
	cleanDir := cleanAbsDir(dir)
	mu := lockDir(cleanDir)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return "", err
	}
	trPath := nativeTranscriptPath(home, id)
	var rawRecords [][]byte
	if fileExistsRegular(trPath) {
		var err error
		rawRecords, err = readCompactJSONLLines(trPath)
		if err != nil {
			return "", err
		}
	}
	lines, err := buildDerivedLines(id, cwd, title, rawRecords)
	if err != nil {
		return "", err
	}
	derivedPath := filepath.Join(cleanDir, id+".jsonl")
	if _, err := transcript.WriteDerived(derivedPath, lines); err != nil {
		return "", err
	}
	return derivedPath, nil
}

// MaterializeSession refreshes one session's derived transcript.
func (t Transcript) MaterializeSession(ctx context.Context, home, dir, id string) ([]sessions.Warning, error) {
	if !sessions.ValidSessionID(id) {
		return nil, fmt.Errorf("无效的 agy 会话 ID：%q", id)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	summaries, err := readSummaryIndex(home)
	if err != nil {
		return nil, err
	}
	entry, hasSummary := summaries[id]
	if hasSummary && entry.ParentID != "" {
		return nil, nil
	}

	trPath := nativeTranscriptPath(home, id)
	hasTranscript := fileExistsRegular(trPath)
	dbPath := nativeConversationDBPath(home, id)
	if !hasTranscript && !fileExistsRegular(dbPath) {
		return nil, nil
	}

	var rawRecords [][]byte
	if hasTranscript {
		rawRecords, err = readCompactJSONLLines(trPath)
		if err != nil {
			return nil, err
		}
	}
	cwd, title := resolveSessionMeta(home, id, entry, hasSummary, rawRecords)
	lines, err := buildDerivedLines(id, cwd, title, rawRecords)
	if err != nil {
		return nil, err
	}

	cleanDir := cleanAbsDir(dir)
	mu := lockDir(cleanDir)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return nil, err
	}
	_, err = transcript.WriteDerived(filepath.Join(cleanDir, id+".jsonl"), lines)
	return nil, err
}

// RenderPackage renders a frozen opaque package (package.tar) into the same
// derived JSONL record stream used by normal discovery.
func (Transcript) RenderPackage(payload []byte) ([][]byte, error) {
	meta, rawRecords, err := readPackageTranscript(payload)
	if err != nil {
		return nil, err
	}
	return buildDerivedLines(meta.ID, meta.SourceCWD, meta.Title, rawRecords)
}

func resolveSessionMeta(home, id string, entry summaryEntry, hasSummary bool, rawRecords [][]byte) (cwd, title string) {
	if wsURI, _, err := readConversationMetadata(nativeConversationDBPath(home, id)); err == nil && wsURI != "" {
		cwd = fileURIToPath(wsURI)
	}
	if hasSummary {
		if cwd == "" {
			cwd = entry.CWD
		}
		title = entry.Title
		if title == "" && entry.Preview != "" {
			title = transcript.ShortTitle(cleanUserRequestText(entry.Preview), 90)
		}
	}
	if title == "" {
		for _, raw := range rawRecords {
			var nr nativeRecord
			if json.Unmarshal(raw, &nr) != nil || nr.Type != "USER_INPUT" {
				continue
			}
			text := cleanUserRequestText(nr.Content)
			if transcript.GenuinePrompt(text) {
				title = transcript.ShortTitle(text, 90)
				break
			}
		}
	}
	return cwd, title
}

func buildDerivedLines(id, cwd, title string, rawRecords [][]byte) ([][]byte, error) {
	metaBytes, err := json.Marshal(metaLine{
		Kind:  "meta",
		ID:    id,
		CWD:   cwd,
		Title: title,
	})
	if err != nil {
		return nil, err
	}
	lines := make([][]byte, 0, 1+len(rawRecords))
	lines = append(lines, metaBytes)
	for _, raw := range rawRecords {
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			continue
		}
		line, err := json.Marshal(recordLine{
			Kind:   "record",
			Record: json.RawMessage(compact.Bytes()),
		})
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	return lines, nil
}

func listConversationDBIDs(home string) ([]string, error) {
	dir := filepath.Join(home, conversationsDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 agy 会话目录失败：%w", err)
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".db") {
			continue
		}
		id := strings.TrimSuffix(name, filepath.Ext(name))
		if !sessions.ValidSessionID(id) {
			continue
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func readCompactJSONLLines(path string) ([][]byte, error) {
	clean, err := safefs.PlainAbsolutePath(path, true)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(clean)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64<<10)
	var lines [][]byte
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && len(trimmed) <= maxNativeLineSize && json.Valid(trimmed) {
			cp := make([]byte, len(trimmed))
			copy(cp, trimmed)
			lines = append(lines, cp)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return lines, nil
}

func removeStaleDerived(dir string, adapter Transcript, keep map[string]struct{}) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !adapter.Match(entry.Name()) {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if _, ok := keep[id]; ok {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
	return nil
}

func fileExistsRegular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

func cleanAbsDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

func lockDir(dir string) *sync.Mutex {
	mu, _ := dirLocks.LoadOrStore(dir, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

func boundText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes]
}

func jsonDecodeWarning(err error) sessions.Warning {
	if sessions.JsonProblemKind(err) == sessions.Truncated {
		return sessions.NewTruncatedWarning()
	}
	return sessions.NewCorruptWarning()
}
