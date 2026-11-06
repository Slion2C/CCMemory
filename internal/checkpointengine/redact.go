package checkpointengine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"unicode/utf8"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions/redact"
)

var jsonString = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)

// RedactFiles rewrites the frozen native objects in place when they contain
// credentials. Record lengths are preserved for history_base byte offsets; a
// replacement that cannot fit its original record fails the capture.
func RedactFiles(manifest *agentstate.Manifest, path func(string) string) (int, error) {
	total := 0
	for i, file := range manifest.Files {
		raw, err := os.ReadFile(path(file.SHA256))
		if err != nil {
			return 0, err
		}
		if !utf8.Valid(raw) {
			return 0, fmt.Errorf("原生文件编码无法安全脱敏：%s", file.Path)
		}
		var safe []byte
		if file.Kind == agentstate.KindTranscript || file.Kind == agentstate.KindSubagentTranscript || file.Kind == "history-base" {
			var out bytes.Buffer
			for len(raw) > 0 {
				line, rest, lf := bytes.Cut(raw, []byte("\n"))
				redacted, n, err := RedactRecord(line)
				if err != nil {
					return 0, err
				}
				out.Write(redacted)
				if lf {
					out.WriteByte('\n')
				}
				total += n
				raw = rest
			}
			safe = out.Bytes()
		} else if json.Valid(raw) {
			// Sidecar JSON has no transcript offsets; retain its structure.
			safe, _, err = RedactRecord(raw)
			if err != nil {
				return 0, err
			}
			if !bytes.Equal(raw, safe) {
				total++
			}
		} else {
			safe = []byte(redact.Text(string(raw)))
			if !bytes.Equal(raw, safe) {
				total++
			}
		}
		sum := sha256.Sum256(safe)
		digest := hex.EncodeToString(sum[:])
		if digest == file.SHA256 {
			continue
		}
		if err := atomicfile.Write(path(digest), safe); err != nil {
			return 0, err
		}
		manifest.Files[i].SHA256 = digest
	}
	return total, nil
}

// RedactRecord replaces only affected JSON strings. It preserves record
// lengths for history_base byte offsets and rejects a replacement that cannot
// fit its original record.
func RedactRecord(line []byte) ([]byte, int, error) {
	if !json.Valid(line) {
		return nil, 0, fmt.Errorf("原生记录无法脱敏：JSON 无效")
	}
	var out bytes.Buffer
	previous := 0
	sensitive := false
	count := 0
	for _, span := range jsonString.FindAllIndex(line, -1) {
		gap := line[previous:span[0]]
		out.Write(gap)
		raw := line[span[0]:span[1]]
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, 0, err
		}
		rest := bytes.TrimSpace(line[span[1]:])
		key := len(rest) > 0 && rest[0] == ':'
		if key {
			sensitive = redact.SecretKey(value)
			if sensitive {
				token := bytes.TrimSpace(rest[1:])
				if len(token) == 0 || token[0] != '"' {
					return nil, 0, fmt.Errorf("原生记录包含无法安全脱敏的结构化凭据")
				}
			}
			out.Write(raw)
		} else {
			cleaned := redact.Text(value)
			if sensitive && bytes.Equal(bytes.TrimSpace(gap), []byte(":")) {
				cleaned = "[REDACTED:SECRET]"
			}
			if cleaned != value {
				b, _ := json.Marshal(cleaned)
				out.Write(b)
				count++
			} else {
				out.Write(raw)
			}
			sensitive = false
		}
		previous = span[1]
	}
	if count == 0 {
		return line, 0, nil
	}
	out.Write(line[previous:])
	if out.Len() > len(line) {
		return nil, 0, fmt.Errorf("原生记录脱敏后超出原字节边界")
	}
	out.Write(bytes.Repeat([]byte(" "), len(line)-out.Len()))
	return out.Bytes(), count, nil
}
