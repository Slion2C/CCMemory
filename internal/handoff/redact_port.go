package handoff

// Redactor is the Hub-side summary redaction replay port. The app wires the
// concrete rules, so handoffhub depends on handoff and its injected ports only.
type Redactor interface {
	Text(string) string
	RuleVersion() string
}
