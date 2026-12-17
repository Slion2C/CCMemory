package checkpointengine

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"unicode/utf8"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions/redact"
)

var jsonString = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)

// RedactFiles rewrites the frozen native objects in place when they contain
// credentials. Transcript and history-base record lengths are preserved for
// history_base byte offsets; an over-long replacement falls back to an
// equal-length mask. Sidecar JSON has no offset dependency and may change
// length.
//
// Transcript-like files are streamed one record at a time into a temporary file
// beside the content-addressed destination. A large native transcript therefore
// costs one buffered line, not the whole file twice, while the destination is
// still replaced atomically. Files whose redacted bytes equal the input keep
// their existing object and gain no copy.
func RedactFiles(manifest *agentstate.Manifest, path func(string) string) (int, error) {
	total := 0
	for i, file := range manifest.Files {
		if isTranscriptKind(file.Kind) {
			digest, n, changed, err := redactTranscriptFile(path(file.SHA256), file.SHA256, file.Path, path)
			if err != nil {
				return 0, err
			}
			total += n
			if changed {
				manifest.Files[i].SHA256 = digest
			}
			continue
		}
		raw, err := os.ReadFile(path(file.SHA256))
		if err != nil {
			return 0, err
		}
		if !utf8.Valid(raw) {
			if file.Kind == agentstate.KindOpaque {
				// Binary opaque native packages (such as Antigravity's
				// tar/SQLite archive) cannot be text-redacted in place without
				// corrupting their container; preserve the verified archive
				// bytes unchanged while still redacting UTF-8 opaque packages
				// (such as OpenCode's package.json) below.
				continue
			}
			return 0, fmt.Errorf("原生文件编码无法安全脱敏：%s", file.Path)
		}
		var safe []byte
		if json.Valid(raw) {
			// Sidecar JSON has no transcript offsets; retain its structure.
			var n int
			safe, n, err = RedactJSON(raw)
			if err != nil {
				return 0, fmt.Errorf("%s: %w", file.Path, err)
			}
			total += n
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

func isTranscriptKind(kind string) bool {
	return kind == agentstate.KindTranscript || kind == agentstate.KindSubagentTranscript || kind == "history-base"
}

// redactTranscriptFile streams source line by line through RedactRecord into a
// temporary file in the destination directory. The output digest is computed
// while writing, so the full file never has to be held in memory. When the
// digest matches the source, no redaction happened: the temporary file is
// removed and the caller keeps the original object. Otherwise the temporary file
// is atomically renamed over the content-addressed destination. Every error path
// removes the temporary file.
func redactTranscriptFile(source, sourceDigest, displayPath string, path func(string) string) (digest string, count int, changed bool, err error) {
	in, err := os.Open(source)
	if err != nil {
		return "", 0, false, err
	}
	defer in.Close()
	// The content-addressed destination lives in the same objects directory as
	// the source path: every digest is one flat filename there. Creating the
	// temporary file there keeps the final rename on one filesystem without a
	// cross-device fallback.
	destDir := filepath.Dir(source)
	temp, err := os.CreateTemp(destDir, ".redact-*")
	if err != nil {
		return "", 0, false, err
	}
	tempName := temp.Name()
	committed := false
	defer func() {
		if committed {
			return
		}
		_ = temp.Close()
		_ = os.Remove(tempName)
	}()

	hasher := sha256.New()
	buffered := bufio.NewWriterSize(temp, 64<<10)
	out := io.MultiWriter(buffered, hasher)
	reader := bufio.NewReaderSize(in, 64<<10)
	lineNo := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			lineNo++
			record, lf := line, len(line) > 0 && line[len(line)-1] == '\n'
			if lf {
				record = line[:len(line)-1]
			}
			if !utf8.Valid(record) {
				return "", 0, false, fmt.Errorf("原生文件编码无法安全脱敏：%s", displayPath)
			}
			redacted, n, redactErr := RedactRecord(record)
			if redactErr != nil {
				return "", 0, false, fmt.Errorf("%s:%d: %w", displayPath, lineNo, redactErr)
			}
			if _, err = out.Write(redacted); err != nil {
				return "", 0, false, err
			}
			if lf {
				if _, err = out.Write([]byte("\n")); err != nil {
					return "", 0, false, err
				}
			}
			count += n
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", 0, false, readErr
		}
	}
	if err = buffered.Flush(); err != nil {
		return "", 0, false, err
	}
	if err = temp.Sync(); err != nil {
		return "", 0, false, err
	}
	if err = temp.Close(); err != nil {
		return "", 0, false, err
	}
	digest = hex.EncodeToString(hasher.Sum(nil))
	if digest == sourceDigest {
		// No byte changed. Remove the temporary copy and leave the original
		// content-addressed object untouched.
		if err = os.Remove(tempName); err != nil && !os.IsNotExist(err) {
			return "", 0, false, err
		}
		committed = true
		return digest, count, false, nil
	}
	if err = atomicfile.Replace(tempName, path(digest)); err != nil {
		return "", 0, false, err
	}
	committed = true
	return digest, count, true, nil
}

// RedactRecord replaces affected JSON strings in one transcript or
// history-base record. It preserves the exact record length for history_base
// byte offsets; an over-long replacement falls back to an equal-length mask.
func RedactRecord(line []byte) ([]byte, int, error) {
	return redactLine(line, true)
}

// RedactJSON redacts sidecar JSON. Sidecars have no transcript byte offsets,
// so their bytes may grow or shrink.
func RedactJSON(raw []byte) ([]byte, int, error) {
	return redactLine(raw, false)
}

func redactLine(line []byte, preserveLength bool) ([]byte, int, error) {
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
				if len(token) == 0 {
					return nil, 0, fmt.Errorf("原生记录包含无法安全脱敏的结构化凭据")
				}
				switch token[0] {
				case '"':
					// A string credential is redacted by the value token below.
				case '{', '[':
					// An object or array under a secret-like key cannot be reduced
					// to one marker without dropping its shape: fail closed.
					return nil, 0, fmt.Errorf("原生记录包含无法安全脱敏的结构化凭据")
				default:
					// null, bool and number are not credential values. A field such
					// as {"private": false, "max_token": 4096} is ordinary config.
					sensitive = false
				}
			}
			out.Write(raw)
		} else {
			cleaned := redact.Text(value)
			if sensitive && bytes.Equal(bytes.TrimSpace(gap), []byte(":")) {
				cleaned = "[REDACTED:SECRET]"
			}
			if cleaned != value {
				replacement, err := encodeJSONString(cleaned)
				if err != nil {
					return nil, 0, err
				}
				if preserveLength && len(replacement) > len(raw) {
					// A fixed marker can exceed a very short secret. Keep the
					// record boundary with an all-ASCII mask of the same width.
					replacement = sameLengthMask(raw)
				}
				out.Write(replacement)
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
	if !preserveLength {
		return out.Bytes(), count, nil
	}
	if out.Len() > len(line) {
		return nil, 0, fmt.Errorf("原生记录脱敏后超出原字节边界")
	}
	out.Write(bytes.Repeat([]byte(" "), len(line)-out.Len()))
	return out.Bytes(), count, nil
}

// encodeJSONString encodes one JSON string token without HTML escaping. The
// default json.Marshal form expands <, > and & into \u003c-style escapes, which
// would inflate a redacted record that also contains HTML or generic code such
// as `a && b`; that inflation used to trigger a whole-token mask.
func encodeJSONString(value string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// sameLengthMask returns a JSON string token with exactly the same byte width
// as raw. raw is a quoted JSON string; stars never need JSON escaping.
func sameLengthMask(raw []byte) []byte {
	if len(raw) < 3 {
		return append([]byte(nil), raw...)
	}
	mask := make([]byte, len(raw))
	mask[0] = '"'
	mask[len(mask)-1] = '"'
	for i := 1; i < len(mask)-1; i++ {
		mask[i] = '*'
	}
	return mask
}
