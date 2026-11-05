package claude

import (
	"fmt"

	agentstate "agentrepo/internal/agentstate"
)

// Dependencies declares what a collected Claude package needs beyond its main
// transcript. The main transcript is verified by collection. Companion files
// are collected but not proven complete, and Claude data outside the project
// directory is never collected, so the rules report it as partial.
func (State) Dependencies(_ agentstate.Layout, files []agentstate.SourceFile) []agentstate.Dependency {
	deps := []agentstate.Dependency{{
		Name:   "main-transcript",
		Status: agentstate.DependencyVerified,
		Reason: "主 JSONL 已采集并通过 cwd 与会话 ID 校验",
	}}
	companions := 0
	for _, f := range files {
		if f.Kind != agentstate.KindTranscript {
			companions++
		}
	}
	if companions == 0 {
		deps = append(deps, agentstate.Dependency{
			Name:   "session-companions",
			Status: agentstate.DependencyVerified,
			Reason: "会话目录下没有伴随文件",
		})
	} else {
		deps = append(deps, agentstate.Dependency{
			Name:   "session-companions",
			Status: agentstate.DependencyPartial,
			Reason: fmt.Sprintf("已采集 %d 个伴随文件，原生 resume 是否全部需要未经探针证明", companions),
		})
	}
	deps = append(deps, agentstate.Dependency{
		Name:   "home-outside-project",
		Status: agentstate.DependencyPartial,
		Reason: "项目目录之外的 Claude home 数据未采集，是否影响 resume 未证明",
	})
	return deps
}
