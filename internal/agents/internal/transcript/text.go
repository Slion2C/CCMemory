package transcript

import (
	"encoding/json"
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

// unwrapStructuredPrompt surfaces the human field of a serialized harness
// prompt. Truncating the raw JSON first would make the title unparseable, so
// every adapter gets the readable request text before display bounds apply.
func unwrapStructuredPrompt(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "{") {
		return s
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(trimmed), &value); err != nil {
		return s
	}
	for _, key := range []string{"request", "prompt"} {
		field, ok := value[key].(string)
		if !ok {
			continue
		}
		if text := strings.TrimSpace(field); text != "" {
			return text
		}
	}
	return s
}

// ShortTitle collapses whitespace and bounds a native prompt for list display.
func ShortTitle(s string, n int) string {
	runes := []rune(strings.Join(strings.Fields(unwrapStructuredPrompt(s)), " "))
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
