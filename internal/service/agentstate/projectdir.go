package agentstate

import "strings"

// EncodeProjectDir mirrors how Claude Code names a project directory: every
// rune outside [A-Za-z0-9] becomes one '-'. The mapping is lossy, so there is
// deliberately no inverse; callers keep the original cwd in the manifest.
func EncodeProjectDir(cwd string) string {
	var b strings.Builder
	b.Grow(len(cwd))
	for _, r := range cwd {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('-')
	}
	return b.String()
}
