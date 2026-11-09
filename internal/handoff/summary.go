package handoff

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrSummaryInvalid means a summary body does not have the fixed six-section
// structure the handoff skill contract requires.
var ErrSummaryInvalid = errors.New("摘要结构不合规")

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidSHA256 reports whether value is a lowercase hex SHA-256 digest.
func ValidSHA256(value string) bool {
	return sha256Pattern.MatchString(value)
}

// SummarySections is the fixed heading order every summary must use.
var SummarySections = []string{
	"## 主要请求和意图",
	"## 当前工作涉及的文件和代码片段",
	"## 所有用户消息",
	"## 待办任务",
	"## 正在的工作",
	"## 下一步建议",
}

const (
	// SummarySkillName is the stable name of the embedded summary skill.
	SummarySkillName = "handoff-summary"
	// SummarySkillSoftTokenTarget guides detail level only. It never truncates
	// the "所有用户消息" section, and the platform records actual bytes.
	SummarySkillSoftTokenTarget = 8000
)

// SummarySkillConstraints is the behaviour contract the source agent must
// follow while producing a handoff summary.
var SummarySkillConstraints = []string{
	"只输出摘要，不继续执行任务，不修改任何文件",
	"文件片段必须来自会话历史或对源工作区的只读读取",
	"「所有用户消息」按时间顺序逐条保留原文，不截断、不概括",
	"不确定的信息显式标注“不确定”",
	"不输出模型无法从会话或工作区验证的猜测",
	"待办任务区分用户明确要求与模型推断，推断项标注“推断”",
	"除摘要正文外不输出任何前言、后记或解释",
}

// SummarySkillVersion computes the version recorded for the summary skill. The
// caller passes the actual document bytes, including a local development
// override, so the recorded version always names what ran.
func SummarySkillVersion(document []byte) string {
	sum := sha256.Sum256(document)
	return hex.EncodeToString(sum[:])
}

// EstimateTokens is the recorded heuristic for a summary body: roughly four
// UTF-8 bytes per token. The exact method remains an open product question; the
// record stores the estimate as metadata, never as a limit.
func EstimateTokens(bytes int64) int {
	if bytes <= 0 {
		return 0
	}
	return int((bytes + 3) / 4)
}

// ValidateSummary accepts exactly the six fixed level-two headings in order.
// Content before the first heading is rejected because the skill contract
// forbids preambles. Unknown "## " lines inside a section are ordinary content:
// user messages and code snippets may legitimately contain Markdown headings.
func ValidateSummary(body string) error {
	next := 0
	preamble := false
	fenced := false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if isSummaryFence(trimmed) {
			fenced = !fenced
			continue
		}
		if fenced {
			// Headings inside a fenced code block are quoted content, not
			// structural headings. This matters when a handoff summary quotes
			// a previous handoff summary in "所有用户消息".
			continue
		}
		if next < len(SummarySections) && trimmed == SummarySections[next] {
			next++
			continue
		}
		if isKnownSummaryHeading(trimmed) {
			if next == len(SummarySections) {
				// A duplicate known heading after the final section is a real
				// structural error.
				return fmt.Errorf("%w：标题顺序错误或重复：%q", ErrSummaryInvalid, trimmed)
			}
			// A known heading that is not the next expected one is content:
			// a user message may quote a previous handoff summary.
			continue
		}
		if strings.HasPrefix(trimmed, "## ") {
			// Unknown level-two heading: content when it follows a section,
			// preamble when it appears before the first one.
			if next == 0 {
				preamble = true
			}
			continue
		}
		if next == 0 && trimmed != "" {
			preamble = true
		}
	}
	if preamble {
		return fmt.Errorf("%w：摘要正文前存在前言", ErrSummaryInvalid)
	}
	if next != len(SummarySections) {
		return fmt.Errorf("%w：需要 %d 个固定二级标题，实际 %d 个", ErrSummaryInvalid, len(SummarySections), next)
	}
	return nil
}

func isSummaryFence(trimmed string) bool {
	return strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")
}

func isKnownSummaryHeading(line string) bool {
	for _, section := range SummarySections {
		if line == section {
			return true
		}
	}
	return false
}

// summarySection returns the body between heading and the next known heading.
func summarySection(body, heading string) (string, bool) {
	lines := strings.Split(body, "\n")
	start := -1
	nextHeading := ""
	for i, section := range SummarySections {
		if section == heading && i+1 < len(SummarySections) {
			nextHeading = SummarySections[i+1]
		}
	}
	fenced := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isSummaryFence(trimmed) {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		if start < 0 {
			if trimmed == heading {
				start = i + 1
			}
			continue
		}
		// Only the canonical next section ends this section. Known headings
		// quoted inside "所有用户消息" are content, not section boundaries.
		if nextHeading != "" && trimmed == nextHeading {
			return strings.Join(lines[start:i], "\n"), true
		}
	}
	if start < 0 {
		return "", false
	}
	return strings.Join(lines[start:], "\n"), true
}

// ValidateSummaryUserMessages requires every source user message to appear
// verbatim in the "所有用户消息" section. It complements the skill instruction
// with a platform check, so a summary that condenses or omits a user message is
// rejected instead of stored. Line endings are normalized and surrounding
// whitespace is ignored, but the message text itself is never truncated.
func ValidateSummaryUserMessages(body string, messages []string) error {
	section, ok := summarySection(body, SummarySections[2])
	if !ok {
		return fmt.Errorf("%w：摘要缺少「所有用户消息」段", ErrSummaryInvalid)
	}
	section = normalizeNewlines(section)
	for _, message := range messages {
		want := strings.TrimSpace(normalizeNewlines(message))
		if want == "" {
			continue
		}
		if !strings.Contains(section, want) {
			return fmt.Errorf("%w：所有用户消息段缺少用户原文", ErrSummaryInvalid)
		}
	}
	return nil
}

func normalizeNewlines(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	return strings.ReplaceAll(value, "\r", "\n")
}
