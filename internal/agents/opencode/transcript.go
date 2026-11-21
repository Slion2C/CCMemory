package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	command "agentrepo/internal/agents/command"
	transcript "agentrepo/internal/agents/internal/transcript"
	"agentrepo/internal/platform/atomicfile"
	sessions "agentrepo/internal/sessions"
)

const (
	indexFileName     = ".index.json"
	maxDerivedToolLen = 64 << 10
	// exportBudgetPerScan bounds how many full session exports one directory
	// scan performs. A real opencode api --standalone call costs the CLI's
	// server start, so exporting every session in one scan would exceed the
	// materialize timeout on a home with many sessions. Sessions that miss the
	// budget are listed from the session list immediately (title, directory)
	// and gain their messages on a later scan or on demand from history.
	exportBudgetPerScan = 8
)

var (
	sessionIDPattern = regexp.MustCompile(`^ses[A-Za-z0-9_-]{1,120}$`)
	dirLocks         sync.Map
)

// Transcript understands OpenCode's derived JSONL transcripts and materializes
// them from OpenCode's read-only CLI export endpoint.
type Transcript struct {
	Runner Runner
	Now    func() time.Time
}

var (
	_ sessions.TranscriptAdapter      = Transcript{}
	_ sessions.TranscriptMaterializer = Transcript{}
	_ sessions.SessionIDValidator     = Transcript{}
)

// ValidSessionID reports whether id matches OpenCode's session identifier shape.
func ValidSessionID(id string) bool {
	return sessionIDPattern.MatchString(id)
}

// NewSessionID mints an unused session identity for a new managed launch.
func (Transcript) NewSessionID() (string, bool) {
	id, err := NewSessionID()
	return id, err == nil
}

// NewSessionID returns a fresh OpenCode session ID.
func NewSessionID() (string, error) {
	var raw [10]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("无法生成 OpenCode 会话 ID：%w", err)
	}
	id := "ses_" + hex.EncodeToString(raw[:])
	if !ValidSessionID(id) {
		return "", fmt.Errorf("生成的 OpenCode 会话 ID 无效：%q", id)
	}
	return id, nil
}

// TurnEnded reports whether raw is a derived message line whose type is "idle".
func TurnEnded(raw []byte) bool {
	var env struct {
		Kind    string          `json:"kind"`
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Kind != "message" {
		return false
	}
	var msg struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(env.Message, &msg) == nil && msg.Type == "idle"
}

func (Transcript) Name() string { return Agent }

func (Transcript) RootDir(dir string) string { return dir }

func (Transcript) Match(rel string) bool {
	slash := filepath.ToSlash(rel)
	if strings.Contains(slash, "/") {
		return false
	}
	return strings.HasPrefix(slash, "ses") && strings.HasSuffix(slash, ".jsonl")
}

// CLI returns the executable descriptor terminal launches use.
func (Transcript) CLI() command.CLI { return CLI }

func (Transcript) ResumeArgs(id string) []string {
	if id == "" {
		return nil
	}
	return []string{"--session", id}
}

func (Transcript) Titles(string) map[string]string { return nil }

func (Transcript) ValidSessionID(id string) bool { return ValidSessionID(id) }

// DeriveTurnState infers the newest turn state from the tail of a derived file.
func (Transcript) DeriveTurnState(tail []byte) sessions.TurnState { return DeriveTurnState(tail) }

// DeriveTurnState inspects the last decoded derived record to report coarse live turn state.
func DeriveTurnState(tail []byte) sessions.TurnState {
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		var env struct {
			Kind    string          `json:"kind"`
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if env.Kind == "meta" {
			return sessions.TurnIdle
		}
		if env.Kind != "message" {
			continue
		}
		var msg struct {
			Type    string `json:"type"`
			Content []struct {
				Type  string `json:"type"`
				State struct {
					Status string `json:"status"`
				} `json:"state"`
			} `json:"content"`
		}
		if json.Unmarshal(env.Message, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "idle":
			return sessions.TurnIdle
		case "assistant":
			for _, item := range msg.Content {
				if item.Type == "tool" && (item.State.Status == "running" || item.State.Status == "streaming") {
					return sessions.TurnRunningTool
				}
			}
			return sessions.TurnIdle
		case "user":
			return sessions.TurnThinking
		default:
			return sessions.TurnIdle
		}
	}
	return sessions.TurnIdle
}

type metaLine struct {
	Kind      string  `json:"kind"`
	ID        string  `json:"id"`
	Directory string  `json:"directory"`
	Title     string  `json:"title,omitempty"`
	ParentID  string  `json:"parentID,omitempty"`
	Created   float64 `json:"created,omitempty"`
}

type messageLine struct {
	Kind    string          `json:"kind"`
	Message json.RawMessage `json:"message"`
}

func (t Transcript) Inspect(path string, size int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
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
		var env struct {
			Kind    string          `json:"kind"`
			Message json.RawMessage `json:"message"`
		}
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
			if info.CWD == "" && m.Directory != "" {
				info.CWD = m.Directory
			}
			if explicitTitle == "" && m.Title != "" {
				explicitTitle = m.Title
			}
			if m.ParentID != "" {
				info.Excluded = true
			}
		case "message":
			var msg struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(env.Message, &msg); err != nil {
				if i >= complete && i == len(lines)-1 {
					continue
				}
				rec.Problem(err, i+1)
				continue
			}
			if msg.Type == "user" && heuristic == "" && transcript.GenuinePrompt(msg.Text) {
				heuristic = transcript.ShortTitle(msg.Text, 90)
			}
		default:
			rec.Unknown(env.Kind, i+1)
		}
	}
	info.Title = transcript.FirstNonEmpty(explicitTitle, heuristic)
	if info.Excluded {
		return info, rec.Warnings(), nil
	}
	if info.ID == "" {
		return info, rec.Warnings(), sessions.ErrMissingSessionID
	}
	return info, rec.Warnings(), nil
}

func (Transcript) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	var env messageLine
	if err := json.Unmarshal(line, &env); err != nil {
		return nil, []sessions.Warning{jsonDecodeWarning(err)}
	}
	switch env.Kind {
	case "meta":
		return nil, nil
	case "message":
		return decodeExportMessage(env.Message)
	default:
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", env.Kind))}
	}
}

func decodeExportMessage(raw json.RawMessage) ([]sessions.Message, []sessions.Warning) {
	var hdr struct {
		Type string `json:"type"`
		Time *struct {
			Created float64 `json:"created"`
		} `json:"time"`
	}
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return nil, []sessions.Warning{jsonDecodeWarning(err)}
	}

	var msgs []sessions.Message
	var warnings []sessions.Warning

	switch hdr.Type {
	case "user":
		var u struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &u); err != nil {
			return nil, []sessions.Warning{jsonDecodeWarning(err)}
		}
		if u.Text != "" {
			msgs = append(msgs, sessions.Message{Role: "user", Text: u.Text})
		}
	case "assistant":
		var a struct {
			Content []json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, []sessions.Warning{jsonDecodeWarning(err)}
		}
		for _, itemRaw := range a.Content {
			var part struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(itemRaw, &part); err != nil {
				warnings = append(warnings, jsonDecodeWarning(err))
				continue
			}
			switch part.Type {
			case "text":
				var t struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal(itemRaw, &t); err != nil {
					warnings = append(warnings, jsonDecodeWarning(err))
					continue
				}
				if t.Text != "" {
					msgs = append(msgs, sessions.Message{Role: "assistant", Text: t.Text})
				}
			case "reasoning":
				continue
			case "tool":
				toolMsgs, warn := decodeToolItem(itemRaw)
				msgs = append(msgs, toolMsgs...)
				if warn != nil {
					warnings = append(warnings, *warn)
				}
			default:
				warnings = append(warnings, sessions.NewUnsupportedWarning(fmt.Sprintf("助手内容类型 %q", part.Type)))
			}
		}
	case "compaction":
		msgs = append(msgs, sessions.Message{
			Role: "system",
			Text: "对话已压缩",
			Meta: transcript.NoticeMeta("对话已压缩"),
		})
	case "shell":
		shellMsgs, warn := decodeShellMessage(raw)
		if warn != nil {
			return nil, []sessions.Warning{*warn}
		}
		msgs = append(msgs, shellMsgs...)
	case "system", "synthetic", "skill":
		var n struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, []sessions.Warning{jsonDecodeWarning(err)}
		}
		if strings.TrimSpace(n.Text) != "" {
			msgs = append(msgs, sessions.Message{
				Role: "system",
				Text: n.Text,
				Meta: transcript.NoticeMeta(n.Text),
			})
		}
	case "idle", "agent-switched", "model-switched", "location-switched":
		return nil, nil
	default:
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", hdr.Type))}
	}

	if hdr.Time != nil && hdr.Time.Created > 0 && len(msgs) > 0 {
		stamp := time.UnixMilli(int64(hdr.Time.Created)).UTC().Format(time.RFC3339)
		transcript.StampTime(msgs, stamp)
	}
	return msgs, warnings
}

func decodeToolItem(raw json.RawMessage) ([]sessions.Message, *sessions.Warning) {
	var item struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		State struct {
			Status  string          `json:"status"`
			Input   json.RawMessage `json:"input"`
			Content json.RawMessage `json:"content"`
			Error   *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"state"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		w := jsonDecodeWarning(err)
		return nil, &w
	}
	call := sessions.Message{
		Role: "assistant",
		Meta: transcript.ToolCallMeta(item.ID, item.Name, item.State.Input),
	}
	msgs := []sessions.Message{call}
	if item.State.Status == "completed" || item.State.Status == "error" {
		isError := item.State.Status == "error"
		text := formatToolContent(item.State.Content)
		if isError && item.State.Error != nil && item.State.Error.Message != "" {
			if text == "" {
				text = item.State.Error.Message
			} else {
				text = item.State.Error.Message + "\n" + text
			}
		}
		msgs = append(msgs, sessions.Message{
			Role: "assistant",
			Text: boundText(text, maxDerivedToolLen),
			Meta: transcript.ToolResultMeta(item.ID, isError, item.State.Content),
		})
	}
	return msgs, nil
}

func decodeShellMessage(raw json.RawMessage) ([]sessions.Message, *sessions.Warning) {
	var sh struct {
		ID      string          `json:"id"`
		ShellID string          `json:"shellID"`
		Command string          `json:"command"`
		Status  string          `json:"status"`
		Exit    json.RawMessage `json:"exit"`
		Output  *struct {
			Output string `json:"output"`
		} `json:"output"`
	}
	if err := json.Unmarshal(raw, &sh); err != nil {
		w := jsonDecodeWarning(err)
		return nil, &w
	}
	callID := transcript.FirstNonEmpty(sh.ID, sh.ShellID)
	inputJSON, _ := json.Marshal(struct {
		Command string `json:"command"`
	}{Command: sh.Command})

	msgs := []sessions.Message{{
		Role: "assistant",
		Meta: transcript.ToolCallMeta(callID, "shell", inputJSON),
	}}
	if sh.Status != "" && sh.Status != "running" {
		isError := sh.Status != "exited" || shellExitFailed(sh.Exit)
		var outText string
		var rawOut json.RawMessage
		if sh.Output != nil {
			outText = sh.Output.Output
			rawOut, _ = json.Marshal(outText)
		}
		if outText == "" && sh.Status != "exited" {
			outText = "shell " + sh.Status
		}
		msgs = append(msgs, sessions.Message{
			Role: "assistant",
			Text: boundText(outText, maxDerivedToolLen),
			Meta: transcript.ToolResultMeta(callID, isError, rawOut),
		})
	}
	return msgs, nil
}

func formatToolContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		URI  string `json:"uri"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &items) == nil {
		parts := make([]string, 0, len(items))
		for _, item := range items {
			switch item.Type {
			case "text":
				if item.Text != "" {
					parts = append(parts, item.Text)
				}
			case "file":
				label := transcript.FirstNonEmpty(item.Name, item.URI)
				if label != "" {
					parts = append(parts, "[file: "+label+"]")
				}
			default:
				if item.Text != "" {
					parts = append(parts, item.Text)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return transcript.RawText(raw)
}

func shellExitFailed(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var code float64
	if json.Unmarshal(raw, &code) == nil {
		return code != 0
	}
	return true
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

// Materialize synchronizes OpenCode's derived transcripts under dir against home.
func (t Transcript) Materialize(ctx context.Context, home, dir string) ([]sessions.Warning, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runner := t.runner()
	listed, err := listSessions(ctx, runner, home)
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
	indexPath := filepath.Join(cleanDir, indexFileName)
	prevIndex := readIndex(indexPath)
	nextIndex := make(map[string]float64, len(listed))
	keep := make(map[string]struct{}, len(listed))
	var warnings []sessions.Warning

	var stale []SessionInfo
	for _, info := range listed {
		if !ValidSessionID(info.ID) {
			warnings = append(warnings, sessions.NewInvalidIDWarning(info.ID))
			continue
		}
		keep[info.ID] = struct{}{}
		derivedPath := filepath.Join(cleanDir, info.ID+".jsonl")
		existed := fileExistsRegular(derivedPath)
		if !existed {
			// List the session now from the list call alone; its messages are
			// exported within the budget below or on demand from history.
			if err := writeMetaDerived(derivedPath, info); err != nil {
				warnings = append(warnings, sessions.Warning{
					Detail: fmt.Sprintf("写入派生会话 %s 失败：%v", info.ID, err),
				})
				continue
			}
		}
		prevUpdated, hasPrev := prevIndex[info.ID]
		if existed && hasPrev && prevUpdated == info.Time.Updated && fileExistsRegular(derivedPath) {
			nextIndex[info.ID] = info.Time.Updated
			continue
		}
		stale = append(stale, info)
	}
	sort.SliceStable(stale, func(i, j int) bool { return stale[i].Time.Updated > stale[j].Time.Updated })
	for i, info := range stale {
		if i >= exportBudgetPerScan {
			// Remainder: keep the previous index entry when there is one so the
			// next scan does not redo a completed export; otherwise stay stale.
			if prev, ok := prevIndex[info.ID]; ok {
				nextIndex[info.ID] = prev
			}
			continue
		}
		derivedPath := filepath.Join(cleanDir, info.ID+".jsonl")
		exported, err := exportSession(ctx, runner, home, info.ID)
		if err != nil {
			warnings = append(warnings, sessions.Warning{
				Detail: fmt.Sprintf("导出会话 %s 失败：%v", info.ID, err),
			})
			if prev, ok := prevIndex[info.ID]; ok {
				nextIndex[info.ID] = prev
			}
			continue
		}
		if err := writeExportedDerived(derivedPath, info, exported); err != nil {
			warnings = append(warnings, sessions.Warning{
				Detail: fmt.Sprintf("写入派生会话 %s 失败：%v", info.ID, err),
			})
			if prev, ok := prevIndex[info.ID]; ok {
				nextIndex[info.ID] = prev
			}
			continue
		}
		nextIndex[info.ID] = exported.Info.Time.Updated
	}

	if err := removeStaleDerived(cleanDir, t, keep); err != nil {
		return warnings, err
	}
	if err := writeIndex(indexPath, nextIndex); err != nil {
		return warnings, err
	}
	return warnings, nil
}

// MaterializeSession exports and refreshes one session's derived transcript.
func (t Transcript) MaterializeSession(ctx context.Context, home, dir, id string) ([]sessions.Warning, error) {
	if !ValidSessionID(id) {
		return nil, fmt.Errorf("无效的 OpenCode 会话 ID：%q", id)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cleanDir := cleanAbsDir(dir)
	mu := lockDir(cleanDir)
	mu.Lock()
	defer mu.Unlock()

	derivedPath := filepath.Join(cleanDir, id+".jsonl")
	exported, err := exportSession(ctx, t.runner(), home, id)
	if err != nil {
		if isNotFoundError(err) && fileExistsRegular(derivedPath) {
			return nil, nil
		}
		return nil, err
	}
	return nil, writeExportedLocked(cleanDir, exported)
}

// WriteDerivedFromExport records one already-fetched export as the derived
// transcript, so a caller that had to export the session anyway (handoff target
// binding) does not issue the same CLI call twice. It returns the file path.
func WriteDerivedFromExport(dataDir, home string, exported ExportData) (string, error) {
	if dataDir == "" {
		return "", fmt.Errorf("未配置 AgentRepo 数据目录")
	}
	if !ValidSessionID(exported.Info.ID) {
		return "", fmt.Errorf("无效的 OpenCode 会话 ID：%q", exported.Info.ID)
	}
	dir := sessions.DerivedRoot(sessions.DerivedBase(dataDir), Agent, home)
	mu := lockDir(cleanAbsDir(dir))
	mu.Lock()
	defer mu.Unlock()
	if err := writeExportedLocked(cleanAbsDir(dir), exported); err != nil {
		return "", err
	}
	return filepath.Join(cleanAbsDir(dir), exported.Info.ID+".jsonl"), nil
}

// writeExportedLocked writes one derived file and its index entry; the caller
// holds the directory lock.
func writeExportedLocked(cleanDir string, exported ExportData) error {
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return err
	}
	id := exported.Info.ID
	if err := writeExportedDerived(filepath.Join(cleanDir, id+".jsonl"), exported.Info, exported); err != nil {
		return err
	}
	indexPath := filepath.Join(cleanDir, indexFileName)
	index := readIndex(indexPath)
	index[id] = exported.Info.Time.Updated
	return writeIndex(indexPath, index)
}

func (t Transcript) runner() Runner {
	if t.Runner != nil {
		return t.Runner
	}
	return ExecRunner{}
}

// metaJSON renders the stable first line of one derived transcript. Every
// writer uses it, so a meta-only file and the same file after an export share
// a byte-identical prefix and WriteDerived can append instead of rewriting.
func metaJSON(info SessionInfo) ([]byte, error) {
	return json.Marshal(metaLine{
		Kind:      "meta",
		ID:        info.ID,
		Directory: filepath.FromSlash(info.Location.Directory),
		Title:     info.Title,
		ParentID:  info.ParentID,
		Created:   info.Time.Created,
	})
}

// writeMetaDerived lists a session before any export: one stable meta line.
func writeMetaDerived(derivedPath string, info SessionInfo) error {
	meta, err := metaJSON(info)
	if err != nil {
		return err
	}
	_, err = transcript.WriteDerived(derivedPath, [][]byte{meta})
	return err
}

func writeExportedDerived(derivedPath string, info SessionInfo, exported ExportData) error {
	lines, err := derivedLines(info, exported)
	if err != nil {
		return err
	}
	_, err = transcript.WriteDerived(derivedPath, lines)
	return err
}

// derivedLines renders one export as this adapter's derived JSONL: the stable
// meta line followed by settled messages.
func derivedLines(info SessionInfo, exported ExportData) ([][]byte, error) {
	metaBytes, err := metaJSON(info)
	if err != nil {
		return nil, err
	}
	lines := make([][]byte, 0, 1+len(exported.Messages))
	lines = append(lines, metaBytes)

	total := len(exported.Messages)
	for i, rawMsg := range exported.Messages {
		if !isSettledMessage(i, total, rawMsg) {
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, rawMsg); err != nil {
			return nil, fmt.Errorf("压缩导出消息失败：%w", err)
		}
		line, err := json.Marshal(messageLine{
			Kind:    "message",
			Message: json.RawMessage(compact.Bytes()),
		})
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	return lines, nil
}

// RenderPackage renders a frozen opaque package (the inner export object) as
// the derived transcript. Checkpoint capture and history upload use it so a
// package with no native file still yields an exact record stream.
func (Transcript) RenderPackage(payload []byte) ([][]byte, error) {
	var exported ExportData
	if err := json.Unmarshal(payload, &exported); err != nil {
		return nil, fmt.Errorf("解析 OpenCode 状态包失败：%w", err)
	}
	if exported.Info.ID == "" {
		return nil, fmt.Errorf("OpenCode 状态包缺少 info.id")
	}
	return derivedLines(exported.Info, exported)
}

func isSettledMessage(index, total int, raw json.RawMessage) bool {
	if index < total-1 {
		return true
	}
	var msg struct {
		Type string `json:"type"`
		Time *struct {
			Completed *float64 `json:"completed"`
		} `json:"time"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return true
	}
	if msg.Type == "assistant" && (msg.Time == nil || msg.Time.Completed == nil) {
		return false
	}
	return true
}

func removeStaleDerived(dir string, adapter Transcript, keep map[string]struct{}) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !adapter.Match(entry.Name()) {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".jsonl")
		if _, ok := keep[id]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func readIndex(path string) map[string]float64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return map[string]float64{}
	}
	var idx map[string]float64
	if json.Unmarshal(raw, &idx) != nil || idx == nil {
		return map[string]float64{}
	}
	return idx
}

func writeIndex(path string, idx map[string]float64) error {
	if idx == nil {
		idx = map[string]float64{}
	}
	raw, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, raw)
}

func fileExistsRegular(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular()
}

func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "http 404") || strings.Contains(msg, "not found")
}

func cleanAbsDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

func lockDir(dir string) *sync.Mutex {
	v, _ := dirLocks.LoadOrStore(dir, &sync.Mutex{})
	return v.(*sync.Mutex)
}
