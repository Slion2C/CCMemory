package handoff_test

import (
	"errors"
	"strings"
	"testing"

	"agentrepo/internal/handoff"
)

const validSummary = `## 主要请求和意图
实现交接内核。

## 当前工作涉及的文件和代码片段
- internal/handoff/types.go

## 所有用户消息
用户：实现 #75

## 待办任务
- 无（用户明确要求已完成）

## 正在的工作
切点时刻内核已实现。

## 下一步建议
接入 #77 编排。
`

func TestValidateSummaryAcceptsFixedSixSections(t *testing.T) {
	if err := handoff.ValidateSummary(validSummary); err != nil {
		t.Fatalf("valid summary rejected: %v", err)
	}
	withSubheadings := validSummary + "\n### 附加说明\n子标题不改变六段结构。\n"
	if err := handoff.ValidateSummary(withSubheadings); err != nil {
		t.Fatalf("subheadings rejected: %v", err)
	}
}

func TestValidateSummaryRejectsStructureViolations(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "missing last section", body: strings.Replace(validSummary, "## 下一步建议\n接入 #77 编排。\n", "", 1)},
		{name: "missing middle section", body: strings.Replace(validSummary, "## 待办任务\n- 无（用户明确要求已完成）\n\n", "", 1)},
		{name: "wrong order", body: strings.Replace(validSummary, "## 待办任务\n- 无（用户明确要求已完成）\n\n## 正在的工作", "## 正在的工作\n切点时刻内核已实现。\n\n## 待办任务", 1)},
		{name: "preamble", body: "这是摘要：\n" + validSummary},
		{name: "unknown heading preamble", body: "## 额外段落\n" + validSummary},
		{name: "duplicate known heading", body: validSummary + "\n## 主要请求和意图\n重复。\n"},
		{name: "similar but wrong title", body: strings.Replace(validSummary, "## 所有用户消息", "## 所有用户的消息", 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := handoff.ValidateSummary(tt.body)
			if !errors.Is(err, handoff.ErrSummaryInvalid) {
				t.Fatalf("err = %v, want ErrSummaryInvalid", err)
			}
		})
	}
}

func TestValidateSummaryAcceptsQuotedPreviousSummary(t *testing.T) {
	// A handoff of a handoff quotes the previous summary verbatim in
	// "所有用户消息". Its six headings are content inside a fenced block, not
	// structural headings of the new summary.
	body := strings.Replace(validSummary,
		"用户：实现 #75",
		"```text\n"+validSummary+"```", 1)
	if err := handoff.ValidateSummary(body); err != nil {
		t.Fatalf("quoted previous summary rejected: %v", err)
	}
	if err := handoff.ValidateSummaryUserMessages(body, []string{validSummary}); err != nil {
		t.Fatalf("quoted previous summary missing from user messages: %v", err)
	}
}

func TestValidateSummaryIgnoresUnknownLevelTwoHeadingsInContent(t *testing.T) {
	// A user message or code snippet may itself contain a "## " heading. It is
	// section content, not a structural heading.
	body := strings.Replace(validSummary,
		"用户：实现 #75",
		"用户：实现 #75\n\n## 代码片段\n```\n## 不是标题\n```", 1)
	if err := handoff.ValidateSummary(body); err != nil {
		t.Fatalf("unknown level-two heading in content rejected: %v", err)
	}
}

func TestValidateSummaryUserMessagesRequiresVerbatimText(t *testing.T) {
	body := strings.Replace(validSummary, "用户：实现 #75", "用户：实现 #75\n用户：第二条第\n多行内容", 1)
	messages := []string{"实现 #75", "第二条第\r\n多行内容"}
	if err := handoff.ValidateSummaryUserMessages(body, messages); err != nil {
		t.Fatalf("verbatim messages rejected: %v", err)
	}
	missing := []string{"实现 #75", "被概括过的第二条"}
	if err := handoff.ValidateSummaryUserMessages(body, missing); !errors.Is(err, handoff.ErrSummaryInvalid) {
		t.Fatalf("condensed message err = %v, want ErrSummaryInvalid", err)
	}
	truncated := strings.Replace(validSummary, "用户：实现 #75", "用户：实现 #7", 1)
	if err := handoff.ValidateSummaryUserMessages(truncated, []string{"实现 #75"}); !errors.Is(err, handoff.ErrSummaryInvalid) {
		t.Fatalf("truncated message err = %v, want ErrSummaryInvalid", err)
	}
	if err := handoff.ValidateSummaryUserMessages(validSummary, nil); err != nil {
		t.Fatalf("no messages rejected: %v", err)
	}
}

func TestValidateSummaryUserMessagesRequiresSection(t *testing.T) {
	body := strings.Replace(validSummary, "## 所有用户消息\n用户：实现 #75\n\n", "", 1)
	if err := handoff.ValidateSummaryUserMessages(body, []string{"实现 #75"}); !errors.Is(err, handoff.ErrSummaryInvalid) {
		t.Fatalf("missing section err = %v, want ErrSummaryInvalid", err)
	}
}

func TestSummarySkillContract(t *testing.T) {
	want := []string{
		"## 主要请求和意图",
		"## 当前工作涉及的文件和代码片段",
		"## 所有用户消息",
		"## 待办任务",
		"## 正在的工作",
		"## 下一步建议",
	}
	if len(handoff.SummarySections) != len(want) {
		t.Fatalf("sections = %v", handoff.SummarySections)
	}
	for i := range want {
		if handoff.SummarySections[i] != want[i] {
			t.Fatalf("section[%d] = %q, want %q", i, handoff.SummarySections[i], want[i])
		}
	}
	if handoff.SummarySkillName != "handoff-summary" {
		t.Fatalf("skill name = %q", handoff.SummarySkillName)
	}
	if handoff.SummarySkillSoftTokenTarget != 8000 {
		t.Fatalf("soft token target = %d", handoff.SummarySkillSoftTokenTarget)
	}
	if len(handoff.SummarySkillConstraints) == 0 {
		t.Fatal("skill constraints are empty")
	}
	all := strings.Join(handoff.SummarySkillConstraints, "\n")
	for _, needle := range []string{"只输出摘要", "不修改任何文件", "所有用户消息", "不确定"} {
		if !strings.Contains(all, needle) {
			t.Fatalf("constraints missing %q: %v", needle, handoff.SummarySkillConstraints)
		}
	}

	// Independently known SHA-256 of "abc".
	const abcHash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := handoff.SummarySkillVersion([]byte("abc")); got != abcHash {
		t.Fatalf("version = %q, want %q", got, abcHash)
	}
	if handoff.SummarySkillVersion([]byte("abc")) != handoff.SummarySkillVersion([]byte("abc")) {
		t.Fatal("version is not deterministic")
	}
}

func TestEstimateTokensUsesFourByteHeuristic(t *testing.T) {
	tests := []struct {
		bytes int64
		want  int
	}{
		{0, 0},
		{1, 1},
		{4, 1},
		{5, 2},
		{4000, 1000},
	}
	for _, tt := range tests {
		if got := handoff.EstimateTokens(tt.bytes); got != tt.want {
			t.Fatalf("EstimateTokens(%d) = %d, want %d", tt.bytes, got, tt.want)
		}
	}
}
