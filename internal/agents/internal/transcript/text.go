package transcript

import (
	"strings"

	"agentrepo/internal/platform/agenttext"
)

// GenuinePrompt filters out the synthetic context that both Agents record as
// user turns, so the catalog title comes from what the human actually typed.
// The prefix list is shared with handoff summary validation and target
// injection.
func GenuinePrompt(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && !agenttext.IsPlatformPreamble(s)
}

// shortTitle collapses whitespace and bounds a native prompt for list display.
func ShortTitle(s string, n int) string {
	runes := []rune(strings.Join(strings.Fields(s), " "))
	if len(runes) > n {
		return string(runes[:n]) + "…"
	}
	return string(runes)
}

func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
