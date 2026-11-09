package handoffadapter

import "agentrepo/internal/handoffengine"

func failedPreflight(message string) handoffengine.PreflightOutcome {
	return handoffengine.PreflightOutcome{Passed: false, Message: message}
}
