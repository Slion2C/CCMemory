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
		{name: "extra level two heading", body: validSummary + "\n## 额外段落\n不应接受。\n"},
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
