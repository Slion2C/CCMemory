package transcript

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	sessions "agentrepo/internal/sessions"
)

// Bounds for the GUI metadata. They keep one tool call cheap to transfer even
// when the native record carries a whole file or a compiler log, which is what
// makes the metadata safe for the low-bandwidth projection as well.
const (
	SummaryLimit     = 200
	PreviewLines     = 24
	PreviewLineBytes = 160
	MaxDiffFiles     = 12
	MaxPlanSteps     = 40
	MaxQuestionItems = 8
	MaxQuestionOpts  = 8
	MaxTextBytes     = 4 << 10
)

// ToolCallMeta builds the structured metadata of one tool invocation. The
// result is never nil so callers can attach it unconditionally; Kind is
// BlockPlan or BlockQuestion when the tool is really a task list or a
// question, because those render as their own card.
func ToolCallMeta(callID, name string, input json.RawMessage) *sessions.StructuredMeta {
	meta := &sessions.StructuredMeta{
		Kind:     sessions.BlockToolCall,
		CallID:   callID,
		ToolName: strings.TrimSpace(name),
	}
	fields := decodeToolFields(input)
	meta.Summary = summarizeTool(meta.ToolName, fields)
	meta.Files = diffFilesForTool(meta.ToolName, fields)
	if plan := planForTool(meta.ToolName, fields); len(plan) > 0 {
		meta.Kind = sessions.BlockPlan
		meta.Plan = plan
		meta.Summary = planSummary(plan)
	}
	if questions := questionsForTool(meta.ToolName, fields); len(questions) > 0 {
		meta.Kind = sessions.BlockQuestion
		meta.Questions = questions
		meta.Summary = questions[0].Prompt
	}
	return meta
}

// ToolResultMeta labels one tool result. Content itself stays in Message.Text
// (bounded by the caller); only the correlation ID and error flag belong here.
func ToolResultMeta(callID string, isError bool, content json.RawMessage) *sessions.StructuredMeta {
	return &sessions.StructuredMeta{
		Kind:    sessions.BlockToolResult,
		CallID:  callID,
		IsError: isError,
	}
}

// NoticeMeta is a muted in-conversation divider such as a compaction boundary.
func NoticeMeta(text string) *sessions.StructuredMeta {
	return &sessions.StructuredMeta{Kind: sessions.BlockSystemNotice, Summary: truncate(text, SummaryLimit)}
}

// ApprovalMeta marks a pending permission request. It deliberately carries no
// keystroke: the GUI points the operator back at the terminal.
func ApprovalMeta(toolName, summary string) *sessions.StructuredMeta {
	return &sessions.StructuredMeta{
		Kind:     sessions.BlockApprovalRequest,
		ToolName: strings.TrimSpace(toolName),
		Summary:  truncate(summary, SummaryLimit),
	}
}

// questionEntry is the native shape of one asked question, shared by Claude's
// AskUserQuestion and Codex's request_user_input.
type questionEntry struct {
	Question string `json:"question"`
	Header   string `json:"header"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

// decodeToolFields returns the object form of a tool input, or nil when the
// value is a bare string, a patch, or not valid JSON.
func decodeToolFields(input json.RawMessage) map[string]json.RawMessage {
	if len(input) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(input, &fields) != nil {
		return nil
	}
	return fields
}

// normalizeToolName lowercases a tool name and drops a namespace prefix such as
// "container.exec" so one switch covers the variants both CLIs emit.
func normalizeToolName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if index := strings.LastIndexAny(name, "./"); index >= 0 {
		name = name[index+1:]
	}
	return strings.ReplaceAll(name, "-", "_")
}

func stringField(fields map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok || len(raw) == 0 {
			continue
		}
		if value := RawText(raw); strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// DiffFromPatchLines builds one bounded file summary from unified-hunk lines.
// Each line keeps its native +/-/space prefix, so the preview reads like the
// patch the Agent produced.
func DiffFromPatchLines(path string, lines []string) sessions.DiffFileSummary {
	file := sessions.DiffFileSummary{Path: path}
	for _, line := range lines {
		if strings.HasPrefix(line, "+") {
			file.Additions++
		} else if strings.HasPrefix(line, "-") {
			file.Deletions++
		}
	}
	if len(lines) > 0 {
		file.Preview = joinPreview(lines)
	}
	return file
}

// commandField reads a shell command. Codex stores the argv as a JSON array,
// Claude as one string, so both shapes are joined into one readable line.
func commandField(fields map[string]json.RawMessage) string {
	for _, key := range []string{"command", "cmd", "command_line", "script"} {
		raw, ok := fields[key]
		if !ok || len(raw) == 0 {
			continue
		}
		var argv []string
		if json.Unmarshal(raw, &argv) == nil && len(argv) > 0 {
			return strings.Join(argv, " ")
		}
		if value := RawText(raw); strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// summarizeTool renders the one-line label a card shows before it is expanded.
func summarizeTool(name string, fields map[string]json.RawMessage) string {
	if fields == nil {
		return truncate(strings.TrimSpace(name), SummaryLimit)
	}
	switch normalizeToolName(name) {
	case "bash", "shell", "exec_command", "local_shell", "run_command", "terminal":
		if command := commandField(fields); command != "" {
			return truncate(firstLine(command), SummaryLimit)
		}
	case "read", "view", "notebook_read":
		if path := stringField(fields, "file_path", "path", "file"); path != "" {
			return truncate(path, SummaryLimit)
		}
	case "write", "create_file", "edit", "multiedit", "str_replace", "str_replace_editor":
		if path := stringField(fields, "file_path", "path"); path != "" {
			return truncate(path, SummaryLimit)
		}
	case "grep", "glob", "search", "codebase_search", "file_search":
		pattern := stringField(fields, "pattern", "query", "glob")
		path := stringField(fields, "path")
		return truncate(strings.TrimSpace(pattern+" "+path), SummaryLimit)
	case "webfetch", "web_fetch", "fetch":
		if url := stringField(fields, "url"); url != "" {
			return truncate(url, SummaryLimit)
		}
	}
	if description := stringField(fields, "description", "summary"); description != "" {
		return truncate(description, SummaryLimit)
	}
	if path := stringField(fields, "file_path", "path"); path != "" {
		return truncate(path, SummaryLimit)
	}
	return truncate(strings.TrimSpace(name), SummaryLimit)
}

// diffFilesForTool extracts the changed-file summaries a card can show inline.
func diffFilesForTool(name string, fields map[string]json.RawMessage) []sessions.DiffFileSummary {
	if fields == nil {
		return nil
	}
	switch normalizeToolName(name) {
	case "edit", "str_replace", "str_replace_editor":
		return editSummary(stringField(fields, "file_path", "path"),
			stringField(fields, "old_string", "old_str"),
			stringField(fields, "new_string", "new_str"))
	case "write", "create_file":
		return writeSummary(stringField(fields, "file_path", "path"), stringField(fields, "content", "file_text"))
	case "multiedit":
		path := stringField(fields, "file_path", "path")
		raw := fields["edits"]
		var edits []struct {
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &edits)
		}
		var out []sessions.DiffFileSummary
		var oldText, newText strings.Builder
		for _, edit := range edits {
			oldText.WriteString(edit.OldString)
			oldText.WriteString("\n")
			newText.WriteString(edit.NewString)
			newText.WriteString("\n")
		}
		if oldText.Len() > 0 || newText.Len() > 0 {
			out = append(out, editSummary(path, oldText.String(), newText.String())...)
		}
		return out
	case "apply_patch":
		patch := stringField(fields, "patch", "input")
		if patch == "" {
			// Codex passes the patch as the whole tool input, not as a field.
			patch = stringField(fields, "content")
		}
		return PatchSummaries(patch)
	}
	return nil
}

// PatchSummaries parses a Codex "*** Begin Patch" body into per-file summaries.
// Unknown lines are ignored, so a future patch verb degrades to a file name
// without a preview instead of an error.
func PatchSummaries(patch string) []sessions.DiffFileSummary {
	var out []sessions.DiffFileSummary
	current := -1
	for _, line := range strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "*** Update File: "), strings.HasPrefix(line, "*** Add File: "),
			strings.HasPrefix(line, "*** Delete File: "):
			path := strings.TrimSpace(line[strings.Index(line, ":")+1:])
			out = append(out, sessions.DiffFileSummary{Path: path})
			current = len(out) - 1
			if current+1 > MaxDiffFiles {
				return out[:MaxDiffFiles]
			}
			continue
		case strings.HasPrefix(line, "*** Begin Patch"), strings.HasPrefix(line, "*** End Patch"):
			continue
		}
		if current < 0 {
			continue
		}
		if strings.HasPrefix(line, "+") {
			out[current].Additions++
		} else if strings.HasPrefix(line, "-") {
			out[current].Deletions++
		}
		addPreviewLine(&out[current], line)
	}
	return out
}

func editSummary(path, oldText, newText string) []sessions.DiffFileSummary {
	if path == "" {
		return nil
	}
	file := sessions.DiffFileSummary{
		Path:      path,
		Additions: countLines(newText),
		Deletions: countLines(oldText),
	}
	file.Preview = buildEditPreview(path, oldText, newText)
	return []sessions.DiffFileSummary{file}
}

func writeSummary(path, content string) []sessions.DiffFileSummary {
	if path == "" {
		return nil
	}
	file := sessions.DiffFileSummary{Path: path, Additions: countLines(content)}
	var preview []string
	for _, line := range splitBounded(content) {
		preview = append(preview, "+"+line)
	}
	file.Preview = joinPreview(preview)
	return []sessions.DiffFileSummary{file}
}

// buildEditPreview renders a bounded unified-style preview: the removed lines,
// then the added ones. It is deliberately not a minimal diff: the card explains
// what changed, and the canonical history or the terminal holds the real patch.
func buildEditPreview(path, oldText, newText string) string {
	header := []string{"--- a/" + path, "+++ b/" + path}
	removed := splitBounded(oldText)
	added := splitBounded(newText)
	return joinPreview(append(header, append(prefixLines(removed, "-"), prefixLines(added, "+")...)...))
}

func prefixLines(lines []string, prefix string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, prefix+line)
	}
	return out
}

// addPreviewLine appends one bounded line, keeping existing preview bytes in
// scope so one huge hunk cannot grow the summary.
func addPreviewLine(file *sessions.DiffFileSummary, line string) {
	if len(file.Preview) > PreviewLines*PreviewLineBytes {
		return
	}
	lines := strings.Split(file.Preview, "\n")
	if file.Preview == "" {
		lines = nil
	}
	if len(lines) >= PreviewLines {
		return
	}
	file.Preview = strings.Join(append(lines, truncate(line, PreviewLineBytes)), "\n")
}

func joinPreview(lines []string) string {
	if len(lines) > PreviewLines {
		lines = lines[:PreviewLines]
	}
	for i := range lines {
		lines[i] = truncate(lines[i], PreviewLineBytes)
	}
	return strings.Join(lines, "\n")
}

// splitBounded splits text into lines, stopping at MaxTextBytes so a whole-file
// Write never becomes an unbounded string operation.
func splitBounded(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if len(text) > MaxTextBytes {
		text = text[:MaxTextBytes]
	}
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

func countLines(text string) int {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if text == "" {
		return 0
	}
	return len(strings.Split(strings.TrimSuffix(text, "\n"), "\n"))
}

// planForTool extracts an Agent-authored task list from TodoWrite or
// update_plan.
func planForTool(name string, fields map[string]json.RawMessage) []sessions.PlanStep {
	if fields == nil {
		return nil
	}
	raw := fields["todos"]
	if normalizeToolName(name) == "update_plan" || normalizeToolName(name) == "plan" {
		raw = fields["plan"]
	}
	if len(raw) == 0 {
		return nil
	}
	var items []struct {
		Content  string `json:"content"`
		Step     string `json:"step"`
		Status   string `json:"status"`
		Active   string `json:"activeForm"`
		Priority string `json:"priority"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	out := make([]sessions.PlanStep, 0, len(items))
	for _, item := range items {
		label := strings.TrimSpace(item.Content)
		if label == "" {
			label = strings.TrimSpace(item.Step)
		}
		if label == "" {
			continue
		}
		status := strings.TrimSpace(item.Status)
		if status == "" {
			status = "pending"
		}
		out = append(out, sessions.PlanStep{Step: truncate(label, SummaryLimit), Status: status})
		if len(out) >= MaxPlanSteps {
			break
		}
	}
	return out
}

func planSummary(plan []sessions.PlanStep) string {
	done := 0
	for _, step := range plan {
		if step.Status == "completed" {
			done++
		}
	}
	return fmt.Sprintf("任务清单 %d/%d 已完成", done, len(plan))
}

// questionsForTool extracts a structured question from AskUserQuestion or
// request_user_input.
func questionsForTool(name string, fields map[string]json.RawMessage) []sessions.QuestionItem {
	if fields == nil {
		return nil
	}
	switch normalizeToolName(name) {
	case "askuserquestion", "request_user_input", "ask_user", "question":
	default:
		return nil
	}
	raw := fields["questions"]
	if len(raw) == 0 {
		raw = fields["question"]
	}
	if len(raw) == 0 {
		return nil
	}
	var items []questionEntry
	if json.Unmarshal(raw, &items) != nil {
		var single questionEntry
		if json.Unmarshal(raw, &single) != nil || single.Question == "" {
			return nil
		}
		items = append(items, single)
	}
	out := make([]sessions.QuestionItem, 0, len(items))
	for _, item := range items {
		if strings.TrimSpace(item.Question) == "" {
			continue
		}
		entry := sessions.QuestionItem{
			Header: truncate(strings.TrimSpace(item.Header), SummaryLimit),
			Prompt: truncate(strings.TrimSpace(item.Question), SummaryLimit),
		}
		for _, option := range item.Options {
			label := strings.TrimSpace(option.Label)
			if label == "" {
				continue
			}
			entry.Options = append(entry.Options, truncate(label, SummaryLimit))
			if len(entry.Options) >= MaxQuestionOpts {
				break
			}
		}
		out = append(out, entry)
		if len(out) >= MaxQuestionItems {
			break
		}
	}
	return out
}

func firstLine(text string) string {
	if index := strings.IndexAny(text, "\r\n"); index >= 0 {
		return strings.TrimSpace(text[:index])
	}
	return strings.TrimSpace(text)
}

// truncate bounds one label to limit bytes without splitting a UTF-8 rune.
func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !isRuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// IntField reads an integer that a native record may store as a number or a
// string.
func IntField(fields map[string]json.RawMessage, key string) int {
	raw, ok := fields[key]
	if !ok {
		return 0
	}
	var number int
	if json.Unmarshal(raw, &number) == nil {
		return number
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if parsed, err := strconv.Atoi(strings.TrimSpace(text)); err == nil {
			return parsed
		}
	}
	return 0
}
