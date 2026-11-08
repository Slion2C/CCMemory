package agentstate

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// AttachmentMode tells an adapter's rewrite pass how to treat structured local
// attachment references. The zero value is the v1 default-deny audit.
type AttachmentMode uint8

const (
	// AttachmentDenyUndeclared blocks every structured local reference.
	AttachmentDenyUndeclared AttachmentMode = iota
	// AttachmentAllowDeclared rewrites exactly the declared references and
	// blocks every other local reference. It behaves like the default when no
	// references are declared.
	AttachmentAllowDeclared
	// AttachmentEngineManaged defers local-reference validation to the engine's
	// discovery pass. Export-time adapter scans use it; a restore never does.
	AttachmentEngineManaged
)

// RewriteOptions describes the one path relocation a restore performs.
type RewriteOptions struct {
	SessionID  string // expected native identity, when supplied by a restore plan
	CLIVersion string // expected source writer version
	SourceCWD  string
	SourceOS   string // "windows" compares cwd case-insensitively and across separators
	TargetCWD  string
	AgentData  json.RawMessage // adapter-specific, verified rewrite parameters

	// Attachments is the declared reference-rewrite table for this transcript.
	// Only these values (and the cwd fields) may change.
	Attachments []AttachmentRewrite
	// AttachmentMode selects the audit policy for structured local references.
	AttachmentMode AttachmentMode
}

// AttachmentsForRecord returns the declared rewrites for one record index. The
// slice is a view of opts.Attachments; callers must not modify it.
func (o RewriteOptions) AttachmentsForRecord(record int) []AttachmentRewrite {
	if len(o.Attachments) == 0 {
		return nil
	}
	var out []AttachmentRewrite
	for _, rewrite := range o.Attachments {
		if rewrite.Record == record {
			out = append(out, rewrite)
		}
	}
	return out
}

// RewriteStats reports what one transcript pass changed.
type RewriteStats struct {
	Lines      int
	Rewritten  int
	Malformed  int
	MissingCWD int
}

// HasCWD reports whether at least one record carried the relocated cwd.
func (s RewriteStats) HasCWD() bool { return s.Rewritten > 0 }

// splitTerminator separates the JSON payload from its line ending. CRLF and a
// missing final newline are both preserved.
func SplitTerminator(line []byte) (payload, terminator []byte) {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		if n > 1 && line[n-2] == '\r' {
			return line[:n-2], line[n-2:]
		}
		return line[:n-1], line[n-1:]
	}
	return line, nil
}

type Span struct{ Start, End int }

// findCWDSpans locates the string values of top-level "cwd" members. data is
// known to be valid JSON. Nested members and the literal text "cwd" inside a
// string are ignored.
func FindCWDSpans(data []byte, start int) ([]Span, bool, error) {
	var spans []Span
	depth := 0
	var lastSig byte
	nonString := false
	for i := start; i < len(data); {
		c := data[i]
		switch c {
		case '"':
			end := stringTokenEnd(data, i)
			if end < 0 {
				return nil, false, errors.New("无法定位 JSON 字符串结尾")
			}
			if depth == 1 && (lastSig == '{' || lastSig == ',') {
				var key string
				if err := json.Unmarshal(data[i:end+1], &key); err == nil && key == "cwd" {
					j := end + 1
					for j < len(data) && IsSpace(data[j]) {
						j++
					}
					if j >= len(data) || data[j] != ':' {
						return nil, false, errors.New("顶层 cwd 缺少冒号")
					}
					j++
					for j < len(data) && IsSpace(data[j]) {
						j++
					}
					if j < len(data) && data[j] == '"' {
						valueEnd := stringTokenEnd(data, j)
						if valueEnd < 0 {
							return nil, false, errors.New("无法定位 cwd 字符串结尾")
						}
						spans = append(spans, Span{Start: j, End: valueEnd + 1})
						i = valueEnd + 1
						lastSig = 0
						continue
					}
					nonString = true
					i = j
					lastSig = 0
					continue
				}
			}
			i = end + 1
			lastSig = 0
		case '{', '[':
			depth++
			lastSig = c
			i++
		case '}', ']':
			depth--
			lastSig = c
			i++
		case ',', ':':
			lastSig = c
			i++
		default:
			if IsSpace(c) {
				i++
				continue
			}
			// A primitive token. Skip to the next structural byte or space.
			for i < len(data) {
				b := data[i]
				if IsSpace(b) || b == ',' || b == '}' || b == ']' || b == ':' {
					break
				}
				i++
			}
			lastSig = 'v'
		}
	}
	return spans, nonString, nil
}

// stringTokenEnd returns the index of the closing quote, or -1.
func stringTokenEnd(data []byte, start int) int {
	for i := start + 1; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

func EncodeJSONString(value string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// cwdEquivalent compares a recorded cwd with the manifest's source cwd. On
// Windows the comparison ignores case, separator style and trailing
// separators, because the same directory is commonly written both ways.
func CwdEquivalent(recorded, source, sourceOS string) bool {
	if sourceOS == "windows" {
		return strings.EqualFold(normalizeWindowsPath(recorded), normalizeWindowsPath(source))
	}
	return trimTrailingSlash(recorded) == trimTrailingSlash(source)
}

func normalizeWindowsPath(path string) string {
	return trimTrailingSlash(strings.ReplaceAll(path, `\`, "/"))
}

func trimTrailingSlash(path string) string {
	for len(path) > 1 && (path[len(path)-1] == '/' || path[len(path)-1] == '\\') {
		path = path[:len(path)-1]
	}
	return path
}

// readLine returns one line including its terminator. It rejects a single
// record larger than maxLineBytes instead of buffering without bound.
func ReadLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > MaxLineBytes {
			return nil, ErrOversizedRecord
		}
		if err == nil {
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(line) == 0 {
				return nil, io.EOF
			}
			return line, nil
		}
		return nil, err
	}
}

type lineStats struct{ Rewritten, Missing, Malformed int }

func RewriteLine(line []byte, scanStart int, opts RewriteOptions) ([]byte, lineStats, error) {
	var stats lineStats
	payload, terminator := SplitTerminator(line)
	if len(bytes.TrimSpace(payload[scanStart:])) == 0 {
		return line, stats, nil
	}
	if !json.Valid(payload[scanStart:]) {
		stats.Malformed = 1
		return line, stats, nil
	}
	spans, nonString, err := FindCWDSpans(payload, scanStart)
	if err != nil {
		return nil, stats, err
	}
	if nonString {
		return nil, stats, fmt.Errorf("%w：顶层 cwd 不是字符串", ErrSessionMismatch)
	}
	if len(spans) == 0 {
		return line, stats, nil
	}

	replacement, err := EncodeJSONString(opts.TargetCWD)
	if err != nil {
		return nil, stats, err
	}
	type edit struct {
		span Span
		text []byte
	}
	var edits []edit
	for _, sp := range spans {
		var old string
		if err := json.Unmarshal(payload[sp.Start:sp.End], &old); err != nil {
			return nil, stats, fmt.Errorf("%w：无法解析顶层 cwd", ErrSessionMismatch)
		}
		if old == "" {
			stats.Missing++
			continue
		}
		if !CwdEquivalent(old, opts.SourceCWD, opts.SourceOS) {
			return nil, stats, fmt.Errorf("%w：cwd 为 %q，期望 %q",
				ErrSessionMismatch, old, opts.SourceCWD)
		}
		edits = append(edits, edit{span: sp, text: replacement})
		stats.Rewritten++
	}
	if len(edits) == 0 {
		return line, stats, nil
	}

	var out bytes.Buffer
	out.Grow(len(payload) + len(edits)*len(replacement))
	last := 0
	for _, e := range edits {
		out.Write(payload[last:e.span.Start])
		out.Write(e.text)
		last = e.span.End
	}
	out.Write(payload[last:])
	out.Write(terminator)
	result := out.Bytes()
	if !json.Valid(result[scanStart:]) {
		return nil, stats, fmt.Errorf("%w：重写后不是合法 JSON", ErrSessionMismatch)
	}
	return result, stats, nil
}
