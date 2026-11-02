// Package redact removes credentials from the in-memory copy uploaded by a
// Runner. It never opens or writes the native transcript file.
package redact

import (
	"regexp"
	"strings"

	"agentrepo/internal/model"
)

var (
	privateKeyRE = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	tokenRE      = regexp.MustCompile(`(?:sk-ant-[A-Za-z0-9_-]{20,}|sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9-]{10,}|arp_[A-Za-z0-9_-]{20,}|ard_[A-Za-z0-9_-]{20,})`)
	authRE       = regexp.MustCompile(`(?i)(Authorization\s*:\s*(?:Bearer|Basic)\s+)[^\s"',;]+`)
	assignmentRE = regexp.MustCompile(`(?i)\b([A-Za-z_][A-Za-z0-9_-]*)(\s*[:=]\s*["']?)([^\s"',;]+)`)
)

// Text replaces private-key blocks, common service tokens, authorization
// headers and secret-like key/value assignments in a stable order.
func Text(value string) string {
	value = privateKeyRE.ReplaceAllString(value, "[REDACTED:PRIVATE_KEY]")
	value = tokenRE.ReplaceAllString(value, "[REDACTED:TOKEN]")
	value = authRE.ReplaceAllString(value, `${1}[REDACTED:AUTH]`)
	value = assignmentRE.ReplaceAllStringFunc(value, func(match string) string {
		parts := assignmentRE.FindStringSubmatch(match)
		if len(parts) != 4 || !sensitiveKeyName(parts[1]) {
			return match
		}
		return parts[1] + parts[2] + "[REDACTED:SECRET]"
	})
	return value
}

func sensitiveKeyName(key string) bool {
	key = strings.ToUpper(key)
	parts := strings.FieldsFunc(key, func(r rune) bool { return r == '_' || r == '-' })
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		switch part {
		case "PASSWORD", "SECRET", "CREDENTIAL", "PRIVATE":
			return true
		}
	}
	joined := strings.Join(parts, "_")
	if strings.HasSuffix(joined, "API_KEY") || strings.HasSuffix(joined, "ACCESS_TOKEN") || strings.HasSuffix(joined, "CLIENT_SECRET") {
		return true
	}
	return parts[len(parts)-1] == "TOKEN"
}

// Redact is the concise public alias used by callers that redact one text
// field before serialization.
func Redact(value string) string { return Text(value) }

// Message returns an independent, redacted copy of a decoded message.
func Message(value model.Message) model.Message {
	value.Text = Text(value.Text)
	return value
}

// Messages returns an independent redacted slice. A nil input remains nil.
func Messages(values []model.Message) []model.Message {
	if values == nil {
		return nil
	}
	out := make([]model.Message, len(values))
	for i, value := range values {
		out[i] = Message(value)
		out[i].Role = strings.TrimSpace(out[i].Role)
	}
	return out
}
