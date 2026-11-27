package proxysplit

import (
	"fmt"
	"strings"
)

// Clash Verge Rev keeps its own bypass list in verge.yaml, next to the
// subscription and extension files. The list is YAML, and the repository has no
// YAML dependency: adding one to rewrite two scalars would put a general parser
// in the write path of a file this feature does not own. Instead the editor is
// line-scoped: it replaces the value of system_proxy_bypass (and
// use_default_bypass when asked) and leaves every other byte untouched.

// vergeDefaultBypass is the built-in bypass list Clash Verge Rev applies when
// use_default_bypass is on. The effective list is the union of this and the
// custom entries, so enabling the flag must not make the feature miss entries.
var vergeDefaultBypass = []string{
	"localhost", "127.*", "*.<local>", "<local>",
}

// VergeDocument is a minimal, non-destructive view of verge.yaml.
type VergeDocument struct {
	lines []string
	// newline is the file's original line ending, preserved on write.
	newline string
}

// vergeStyle records how system_proxy_bypass was written, so an edit keeps the
// file's own convention: released builds store a comma-separated string, while
// hand-edited files may use a YAML sequence.
type vergeStyle int

const (
	styleScalar vergeStyle = iota
	styleFlow
	styleBlock
)

// ParseVerge splits the file into lines without interpreting other keys.
func ParseVerge(raw []byte) *VergeDocument {
	newline := "\n"
	if strings.Contains(string(raw), "\r\n") {
		newline = "\r\n"
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	return &VergeDocument{lines: strings.Split(text, "\n"), newline: newline}
}

// Bytes re-encodes the file with its original newline style.
func (d *VergeDocument) Bytes() []byte {
	return []byte(strings.ReplaceAll(strings.Join(d.lines, "\n"), "\n", d.newline))
}

func (d *VergeDocument) find(key string) int {
	prefix := key + ":"
	for index, line := range d.lines {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			return index
		}
	}
	return -1
}

// style reports how the bypass key is currently stored.
func (d *VergeDocument) style() vergeStyle {
	index := d.find("system_proxy_bypass")
	if index < 0 {
		return styleScalar
	}
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(d.lines[index]), "system_proxy_bypass:"))
	switch {
	case rest == "" || rest == "[]":
		// An absent value is most compatible as a scalar.
		return styleScalar
	case strings.HasPrefix(rest, "["):
		return styleFlow
	default:
		return styleScalar
	}
}

// BypassDomains returns the configured custom bypass entries.
func (d *VergeDocument) BypassDomains() ([]string, bool) {
	index := d.find("system_proxy_bypass")
	if index < 0 {
		return nil, true
	}
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(d.lines[index]), "system_proxy_bypass:"))
	switch {
	case rest == "" || rest == "[]":
		return nil, true
	case strings.HasPrefix(rest, "["):
		return parseFlowList(rest)
	}
	// Released builds store one comma-separated string. A bare "- item" follows
	// as a block sequence only when the key line itself is empty, which the case
	// above already handled.
	return splitScalarList(rest), true
}

// DefaultBypass reports whether the client's built-in bypass list is enabled.
func (d *VergeDocument) DefaultBypass() bool {
	index := d.find("use_default_bypass")
	if index < 0 {
		// Absent means the released default, which is true.
		return true
	}
	value := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(d.lines[index]), "use_default_bypass:")))
	return value == "true"
}

// EffectiveBypass is what Windows actually receives: defaults when enabled,
// plus the custom entries.
func (d *VergeDocument) EffectiveBypass() []string {
	custom, _ := d.BypassDomains()
	merged, _ := MergeUnique(nil, custom)
	if d.DefaultBypass() {
		merged, _ = MergeUnique(merged, vergeDefaultBypass)
	}
	return merged
}

// MergeBypass appends the wanted entries to the custom list.
func (d *VergeDocument) MergeBypass(wanted []string) (added []string, err error) {
	existing, ok := d.BypassDomains()
	if !ok {
		return nil, fmt.Errorf("%w：system_proxy_bypass 不是可识别的列表", ErrUnknownLayout)
	}
	merged, added := MergeUnique(existing, wanted)
	if len(added) == 0 {
		return nil, nil
	}
	d.write(merged)
	return added, nil
}

// write stores the list in the file's existing convention.
func (d *VergeDocument) write(values []string) {
	if d.style() == styleFlow {
		quoted := make([]string, len(values))
		for position, value := range values {
			quoted[position] = "\"" + strings.ReplaceAll(value, "\"", "\\\"") + "\""
		}
		d.setValue("system_proxy_bypass", "["+strings.Join(quoted, ", ")+"]")
		return
	}
	// Released builds keep one comma-separated string, so the whole value is
	// quoted once rather than quoting each entry.
	var builder strings.Builder
	builder.WriteString("\"")
	for position, value := range values {
		if position > 0 {
			builder.WriteString(",")
		}
		builder.WriteString(strings.ReplaceAll(value, "\"", "\\\""))
	}
	builder.WriteString("\"")
	d.setValue("system_proxy_bypass", builder.String())
}

// setValue replaces one key's value, keeping indentation and any trailing
// comment-free structure intact.
func (d *VergeDocument) setValue(key, value string) {
	index := d.find(key)
	if index < 0 {
		d.lines = append(d.lines, key+": "+value)
		return
	}
	line := d.lines[index]
	colon := strings.Index(line, ":")
	d.lines[index] = line[:colon+1] + " " + value
}

// splitScalarList splits a comma-separated bypass value, unquoting entries.
func splitScalarList(text string) []string {
	body := trimQuotes(strings.TrimSpace(text))
	parts := strings.Split(body, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		value := trimQuotes(strings.TrimSpace(part))
		if value != "" {
			values = append(values, value)
		}
	}
	return values
}

// VerifiedVergeVersions is the allow-list of releases this build may write.
// A release is added only after its published source, a configuration sample and
// a Windows run confirm the separator and default-entry handling. An empty set
// therefore turns every Clash Verge Rev apply into a manual-step answer, which is
// the honest state of a build that has only verified FlClash on hardware.
var VerifiedVergeVersions = map[string]bool{}

// VergeAutoWriteAllowed reports whether this version may be edited automatically.
func VergeAutoWriteAllowed(version string) bool {
	if version == "" {
		return false
	}
	for allowed := range VerifiedVergeVersions {
		if strings.EqualFold(allowed, version) {
			return true
		}
	}
	return false
}

// VerifyVergeLayout reports a concrete layout problem, or empty when the file
// can be edited without touching unknown content.
func VerifyVergeLayout(raw []byte) string {
	document := ParseVerge(raw)
	if _, ok := document.BypassDomains(); !ok {
		return "system_proxy_bypass 不是可识别的列表"
	}
	return ""
}

func parseFlowList(text string) ([]string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "[") || !strings.HasSuffix(trimmed, "]") {
		return nil, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
	values := make([]string, 0, 8)
	var current strings.Builder
	inQuotes := false
	for _, char := range body {
		switch {
		case char == '"':
			inQuotes = !inQuotes
			current.WriteRune(char)
		case char == ',' && !inQuotes:
			values = append(values, trimQuotes(strings.TrimSpace(current.String())))
			current.Reset()
		default:
			current.WriteRune(char)
		}
	}
	if strings.TrimSpace(current.String()) != "" {
		values = append(values, trimQuotes(strings.TrimSpace(current.String())))
	}
	return values, true
}

func trimQuotes(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

func leadingSpaces(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}
