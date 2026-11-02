package agentstate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// RewriteOptions describes the one path relocation a restore performs.
type RewriteOptions struct {
	SessionID  string // expected native identity, when supplied by a restore plan
	CLIVersion string // expected source writer version
	SourceCWD  string
	SourceOS   string // "windows" compares cwd case-insensitively and across separators
	TargetCWD  string
	AgentData  json.RawMessage // adapter-specific, verified rewrite parameters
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

// rewriteTranscript copies src to dst while replacing the string value of
// every top-level "cwd" member with opts.TargetCWD.
//
// The record bytes outside those value spans are copied verbatim. That is a
// hard requirement: real Claude transcripts use dozens of key orders and
// whitespace styles, and a decode/re-encode round trip would rewrite every
// line. Only the top-level member is touched; nested cwd-like fields are
// historical context and stay untouched.
func rewriteTranscript(ctx context.Context, src io.Reader, dst io.Writer, opts RewriteOptions) (RewriteStats, error) {
	if opts.TargetCWD == "" {
		return RewriteStats{}, fmt.Errorf("%w：目标工作目录为空", ErrSessionMismatch)
	}
	reader := bufio.NewReaderSize(src, 64<<10)
	var stats RewriteStats
	first := true
	for {
		line, err := readLine(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, err
		}
		if stats.Lines%256 == 0 {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
		}
		scanStart := 0
		if first && bytes.HasPrefix(line, []byte{0xEF, 0xBB, 0xBF}) {
			scanStart = 3
		}
		first = false
		stats.Lines++

		out, lineStats, err := rewriteLine(line, scanStart, opts)
		if err != nil {
			return stats, fmt.Errorf("第 %d 行：%w", stats.Lines, err)
		}
		stats.Malformed += lineStats.malformed
		stats.MissingCWD += lineStats.missing
		stats.Rewritten += lineStats.rewritten
		if _, err := dst.Write(out); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

type lineStats struct{ rewritten, missing, malformed int }

func rewriteLine(line []byte, scanStart int, opts RewriteOptions) ([]byte, lineStats, error) {
	var stats lineStats
	payload, terminator := splitTerminator(line)
	if len(bytes.TrimSpace(payload[scanStart:])) == 0 {
		return line, stats, nil
	}
	if !json.Valid(payload[scanStart:]) {
		stats.malformed = 1
		return line, stats, nil
	}
	spans, nonString, err := findCWDSpans(payload, scanStart)
	if err != nil {
		return nil, stats, err
	}
	if nonString {
		return nil, stats, fmt.Errorf("%w：顶层 cwd 不是字符串", ErrSessionMismatch)
	}
	if len(spans) == 0 {
		return line, stats, nil
	}

	replacement, err := encodeJSONString(opts.TargetCWD)
	if err != nil {
		return nil, stats, err
	}
	type edit struct {
		span span
		text []byte
	}
	var edits []edit
	for _, sp := range spans {
		var old string
		if err := json.Unmarshal(payload[sp.start:sp.end], &old); err != nil {
			return nil, stats, fmt.Errorf("%w：无法解析顶层 cwd", ErrSessionMismatch)
		}
		if old == "" {
			stats.missing++
			continue
		}
		if !cwdEquivalent(old, opts.SourceCWD, opts.SourceOS) {
			return nil, stats, fmt.Errorf("%w：cwd 为 %q，期望 %q",
				ErrSessionMismatch, old, opts.SourceCWD)
		}
		edits = append(edits, edit{span: sp, text: replacement})
		stats.rewritten++
	}
	if len(edits) == 0 {
		return line, stats, nil
	}

	var out bytes.Buffer
	out.Grow(len(payload) + len(edits)*len(replacement))
	last := 0
	for _, e := range edits {
		out.Write(payload[last:e.span.start])
		out.Write(e.text)
		last = e.span.end
	}
	out.Write(payload[last:])
	out.Write(terminator)
	result := out.Bytes()
	if !json.Valid(result[scanStart:]) {
		return nil, stats, fmt.Errorf("%w：重写后不是合法 JSON", ErrSessionMismatch)
	}
	return result, stats, nil
}

// splitTerminator separates the JSON payload from its line ending. CRLF and a
// missing final newline are both preserved.
func splitTerminator(line []byte) (payload, terminator []byte) {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		if n > 1 && line[n-2] == '\r' {
			return line[:n-2], line[n-2:]
		}
		return line[:n-1], line[n-1:]
	}
	return line, nil
}

type span struct{ start, end int }

// findCWDSpans locates the string values of top-level "cwd" members. data is
// known to be valid JSON. Nested members and the literal text "cwd" inside a
// string are ignored.
func findCWDSpans(data []byte, start int) ([]span, bool, error) {
	var spans []span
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
					for j < len(data) && isSpace(data[j]) {
						j++
					}
					if j >= len(data) || data[j] != ':' {
						return nil, false, errors.New("顶层 cwd 缺少冒号")
					}
					j++
					for j < len(data) && isSpace(data[j]) {
						j++
					}
					if j < len(data) && data[j] == '"' {
						valueEnd := stringTokenEnd(data, j)
						if valueEnd < 0 {
							return nil, false, errors.New("无法定位 cwd 字符串结尾")
						}
						spans = append(spans, span{start: j, end: valueEnd + 1})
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
			if isSpace(c) {
				i++
				continue
			}
			// A primitive token. Skip to the next structural byte or space.
			for i < len(data) {
				b := data[i]
				if isSpace(b) || b == ',' || b == '}' || b == ']' || b == ':' {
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

func encodeJSONString(value string) ([]byte, error) {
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
func cwdEquivalent(recorded, source, sourceOS string) bool {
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
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxLineBytes {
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
