package handoff

import _ "embed"

// summarySkillDocument is the versioned handoff summary skill shipped with
// the binary. Its content hash is recorded on every handoff summary.
//
//go:embed skill.md
var summarySkillDocument []byte

// SummarySkillDocument returns a copy of the embedded skill document. Callers
// may replace the bytes with a local development override, but must record the
// hash of the bytes they actually used.
func SummarySkillDocument() []byte {
	return append([]byte(nil), summarySkillDocument...)
}

// EmbeddedSummarySkillVersion is the version hash of the shipped document.
func EmbeddedSummarySkillVersion() string {
	return SummarySkillVersion(summarySkillDocument)
}
