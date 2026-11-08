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
// forbids preambles; deeper headings are ordinary section content.
func ValidateSummary(body string) error {
	headings := make([]string, 0, len(SummarySections))
	seenHeading := false
	preamble := false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			seenHeading = true
			headings = append(headings, trimmed)
			continue
		}
		if !seenHeading && trimmed != "" {
			preamble = true
		}
	}
	if preamble {
		return fmt.Errorf("%w：摘要正文前存在前言", ErrSummaryInvalid)
	}
	if len(headings) != len(SummarySections) {
		return fmt.Errorf("%w：需要 %d 个固定二级标题，实际 %d 个", ErrSummaryInvalid, len(SummarySections), len(headings))
	}
	for i, want := range SummarySections {
		if headings[i] != want {
			return fmt.Errorf("%w：第 %d 个标题为 %q，应为 %q", ErrSummaryInvalid, i+1, headings[i], want)
		}
	}
	return nil
}
