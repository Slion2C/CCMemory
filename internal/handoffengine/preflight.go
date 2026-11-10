package handoffengine

// Workspace is the Agent-neutral repository state a handoff preflight checks.
// app fills it from the read-only Git probe, so the rule stays out of the
// composition root and out of the legacy execution package.
type Workspace struct {
	IsGit       bool
	StatusKnown bool
	Clean       bool
	HeadSHA     string
	TreeSHA     string
	RepoKey     string
}

// CheckWorkspace verifies a workspace can be the source or target of a handoff.
// It returns the preflight outcome and true when the workspace passed.
func CheckWorkspace(workspace Workspace) (PreflightOutcome, bool) {
	switch {
	case !workspace.IsGit:
		return failedPreflight("工作区不是 Git 仓库"), false
	case !workspace.StatusKnown:
		return failedPreflight("无法确认工作区状态"), false
	case !workspace.Clean:
		return failedPreflight("工作区有未提交修改"), false
	case workspace.HeadSHA == "":
		return failedPreflight("工作区没有可用的提交"), false
	case workspace.RepoKey == "":
		return failedPreflight("无法归一工作区仓库"), false
	default:
		return PreflightOutcome{}, true
	}
}

// CheckTargetWorkspace applies the source/target repository agreement rule on
// top of CheckWorkspace. Tree identity compares content across snapshot commits.
// Legacy sources without a tree still require an identical commit.
func CheckTargetWorkspace(workspace Workspace, sourceRepoKey, sourceCommit, sourceTree string) (PreflightOutcome, bool) {
	if outcome, ok := CheckWorkspace(workspace); !ok {
		return outcome, false
	}
	if sourceRepoKey != "" && workspace.RepoKey != sourceRepoKey {
		return failedPreflight("目标工作区仓库与源不一致"), false
	}
	if sourceTree != "" {
		if workspace.TreeSHA != sourceTree {
			return failedPreflight("目标工作区代码内容与源不一致"), false
		}
	} else if sourceCommit != "" && workspace.HeadSHA != sourceCommit {
		return failedPreflight("目标工作区提交与源不一致"), false
	}
	return PreflightOutcome{}, true
}

func failedPreflight(message string) PreflightOutcome {
	return PreflightOutcome{Passed: false, Message: message}
}

// ExecutionInput is the subset of the managed execution state handoff
// preflight needs: an input lock or an undelivered input would be lost when the
// source session stops.
type ExecutionInput struct {
	Key         string
	InputHolder string
	InputStates []string
}

// UnconfirmedInputReason names the first input a stop would lose, or returns an
// empty string when every queued input is delivered and no input lock is held.
// app adapts the legacy execution view to this pure rule.
func UnconfirmedInputReason(executions []ExecutionInput, lineageID string) string {
	for _, execution := range executions {
		if execution.Key != lineageID {
			continue
		}
		if execution.InputHolder != "" {
			return "源会话仍有等待确认的输入"
		}
		for _, state := range execution.InputStates {
			if state != "delivered" {
				return "源会话仍有未确认的输入"
			}
		}
	}
	return ""
}
