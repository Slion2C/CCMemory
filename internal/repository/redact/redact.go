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
	secretRE     = regexp.MustCompile(`(?i)\b(api[_-]?key|secret|password|access[_-]?token|client[_-]?secret)\b(\s*[:=]\s*["']?)([^\s"',;]{8,})`)
)

// Text replaces private-key blocks, common service tokens, authorization
// headers and secret-like key/value assignments in a stable order.
func Text(value string) string {
	value = privateKeyRE.ReplaceAllString(value, "[REDACTED:PRIVATE_KEY]")
	value = tokenRE.ReplaceAllString(value, "[REDACTED:TOKEN]")
	value = authRE.ReplaceAllString(value, `${1}[REDACTED:AUTH]`)
	value = secretRE.ReplaceAllString(value, `${1}${2}[REDACTED:SECRET]`)
	return value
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
