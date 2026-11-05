package codex

import (
	"fmt"

	agentstate "agentrepo/internal/agentstate"
)

// Dependencies declares what a collected Codex package needs beyond its
// rollouts. collectCodexChain already checked the history_base closure and the
// prefix boundaries while collecting, so that dependency is verified. The
// native SQLite index and session_index.jsonl are never collected, and no
// probe has shown whether resume needs them, so they stay partial.
func (State) Dependencies(_ agentstate.Layout, files []agentstate.SourceFile) []agentstate.Dependency {
	bases := 0
	for _, f := range files {
		if f.Kind == KindHistoryBase {
			bases++
		}
	}
	return []agentstate.Dependency{
		{
			Name:   "history-base-chain",
			Status: agentstate.DependencyVerified,
			Reason: fmt.Sprintf("导出时已校验 %d 个基底文件的闭包与前缀边界", bases),
		},
		{
			Name:   "native-index",
			Status: agentstate.DependencyPartial,
			Reason: "state*.sqlite 与 session_index.jsonl 未采集，是否影响 resume 未证明",
		},
	}
}
