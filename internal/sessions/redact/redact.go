// Package redact removes credentials from the in-memory copy uploaded by a
// Runner. It never opens or writes the native transcript file.
package redact

import (
	"regexp"
	"strings"
	"unicode"

	"agentrepo/internal/sessions"
)

// RuleVersion identifies the redaction rules recorded with a handoff summary.
// Bump it whenever the patterns below change meaning.
const RuleVersion = "redact-v1"

var (
	privateKeyRE     = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	privateKeyTailRE = regexp.MustCompile(`^[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	tokenRE          = regexp.MustCompile(`(?:sk-ant-[A-Za-z0-9_-]{20,}|sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9-]{10,}|arp_[A-Za-z0-9_-]{20,}|ard_[A-Za-z0-9_-]{20,})`)
	authRE           = regexp.MustCompile(`(?i)(Authorization\s*:\s*(?:Bearer|Basic)\s+)[^\s"',;]+`)
	assignmentRE     = regexp.MustCompile(`(?i)((?:\b|["'])[A-Za-z_][A-Za-z0-9_-]*["']?)(\s*[:=]\s*["']?)([^\s"',;]+)`)
)

// Text replaces private-key blocks, common service tokens, authorization
// headers and secret-like key/value assignments in a stable order.
func Text(value string) string {
	// Adapters can already have clipped a diff preview. A missing END must
	// therefore redact through EOF; an orphan END redacts the preceding tail.
	value = privateKeyRE.ReplaceAllString(value, "[REDACTED:PRIVATE_KEY]")
	value = privateKeyTailRE.ReplaceAllString(value, "[REDACTED:PRIVATE_KEY]")
	value = tokenRE.ReplaceAllString(value, "[REDACTED:TOKEN]")
	value = authRE.ReplaceAllString(value, `${1}[REDACTED:AUTH]`)
	value = assignmentRE.ReplaceAllStringFunc(value, func(match string) string {
		parts := assignmentRE.FindStringSubmatch(match)
		if len(parts) != 4 || !SecretKey(parts[1]) {
			return match
		}
		return parts[1] + parts[2] + "[REDACTED:SECRET]"
	})
	return value
}

// SecretKey reports whether a structured credential field requires masking.
func SecretKey(key string) bool {
	parts := sensitiveKeyParts(key)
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

// sensitiveKeyParts splits key names at separators, camel-case boundaries and
// letter/digit boundaries before the sensitive words are checked. Keeping the
// split words intact prevents similar names such as SECRETARY from matching.
func sensitiveKeyParts(key string) []string {
	key = strings.Trim(key, "\"'")
	var parts []string
	runes := []rune(key)
	start := -1
	var previous rune

	flush := func(end int) {
		if start >= 0 {
			parts = append(parts, strings.ToUpper(string(runes[start:end])))
			start = -1
		}
	}

	for i, current := range runes {
		if current == '_' || current == '-' {
			flush(i)
			previous = 0
			continue
		}
		if start < 0 {
			start = i
		} else if (unicode.IsLower(previous) && unicode.IsUpper(current)) ||
			(unicode.IsLetter(previous) && unicode.IsDigit(current)) ||
			(unicode.IsDigit(previous) && unicode.IsLetter(current)) {
			flush(i)
			start = i
		}
		previous = current
	}
	flush(len(runes))
	return parts
}

// Redact is the concise public alias used by callers that redact one text
// field before serialization.
func Redact(value string) string { return Text(value) }

// Message returns an independent, redacted copy of a decoded message.
func Message(value sessions.Message) sessions.Message {
	value.Text = Text(value.Text)
	value.Meta = Structured(value.Meta)
	return value
}

// Structured returns an independent redacted copy of GUI metadata. A nil input
// stays nil so plain-text records keep their zero overhead.
func Structured(value *sessions.StructuredMeta) *sessions.StructuredMeta {
	if value == nil {
		return nil
	}
	copied := *value
	copied.CallID = Text(copied.CallID)
	copied.ToolName = Text(copied.ToolName)
	copied.Summary = Text(copied.Summary)
	if value.Files != nil {
		copied.Files = make([]sessions.DiffFileSummary, len(value.Files))
		for i, file := range value.Files {
			copied.Files[i] = file
			copied.Files[i].Path = Text(file.Path)
			copied.Files[i].Preview = Text(file.Preview)
		}
	}
	if value.Plan != nil {
		copied.Plan = make([]sessions.PlanStep, len(value.Plan))
		for i, step := range value.Plan {
			copied.Plan[i] = sessions.PlanStep{Step: Text(step.Step), Status: Text(step.Status)}
		}
	}
	if value.Questions != nil {
		copied.Questions = make([]sessions.QuestionItem, len(value.Questions))
		for i, question := range value.Questions {
			options := make([]string, len(question.Options))
			for j, option := range question.Options {
				options[j] = Text(option)
			}
			copied.Questions[i] = sessions.QuestionItem{
				Header: Text(question.Header), Prompt: Text(question.Prompt), Options: options,
			}
		}
	}
	return &copied
}

// Messages returns an independent redacted slice. A nil input remains nil.
func Messages(values []sessions.Message) []sessions.Message {
	if values == nil {
		return nil
	}
	out := make([]sessions.Message, len(values))
	for i, value := range values {
		out[i] = Message(value)
		out[i].Role = strings.TrimSpace(out[i].Role)
	}
	return out
}
