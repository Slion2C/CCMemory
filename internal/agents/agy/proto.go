package agy

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	maxProtoBytes  = 16 << 20
	maxProtoFields = 100000
	maxProtoDepth  = 16
)

var errProtoMalformed = errors.New("agy protobuf 数据无效")

// pathToFileURI converts a native local path to a file:// URI matching agy's
// convention (forward slashes, e.g. file:///E:/project/AgentRepo).
func pathToFileURI(nativePath string) string {
	clean := filepath.Clean(nativePath)
	slash := filepath.ToSlash(clean)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	return u.String()
}

// fileURIToPath converts a file:// URI (including percent-encoded Windows
// drive colons such as file:///e%3A/...) into a clean native path.
func fileURIToPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.HasPrefix(strings.ToLower(raw), "file://") {
		return filepath.Clean(raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	decoded, err := url.PathUnescape(u.Path)
	if err != nil {
		decoded = u.Path
	}
	// On Windows, file:///E:/foo parses as Path="/E:/foo". Strip the leading
	// slash before a drive letter.
	if len(decoded) >= 3 && decoded[0] == '/' && isASCIILetter(decoded[1]) && decoded[2] == ':' {
		decoded = decoded[1:]
	} else if runtime.GOOS == "windows" && u.Host != "" {
		// UNC path: file://server/share/path -> \\server\share\path
		decoded = `\\` + u.Host + filepath.FromSlash(decoded)
		return filepath.Clean(decoded)
	}
	return filepath.Clean(filepath.FromSlash(decoded))
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// extractWorkspaceURIFromTrajectoryMetadata reads the primary workspace file://
// URI from trajectory_metadata_blob (id='main'). Field 1 is a workspace message
// whose field 1 is the URI; field 7 is also the workspace URI.
func extractWorkspaceURIFromTrajectoryMetadata(blob []byte) (string, error) {
	if len(blob) == 0 {
		return "", nil
	}
	if len(blob) > maxProtoBytes {
		return "", fmt.Errorf("%w：blob 超过上限", errProtoMalformed)
	}
	fields, err := parseProtoFields(blob, 0)
	if err != nil {
		return "", err
	}
	var field7 string
	for _, f := range fields {
		if f.wireType != 2 {
			continue
		}
		switch f.num {
		case 1:
			sub, subErr := parseProtoFields(f.val, 1)
			if subErr == nil {
				for _, sf := range sub {
					if sf.num == 1 && sf.wireType == 2 && strings.HasPrefix(string(sf.val), "file://") {
						return string(sf.val), nil
					}
				}
			}
		case 7:
			if field7 == "" && strings.HasPrefix(string(f.val), "file://") {
				field7 = string(f.val)
			}
		}
	}
	return field7, nil
}

// rewriteTrajectoryMetadataWorkspaceURI rewrites any length-delimited field (or
// nested submessage) inside trajectory_metadata_blob that matches one of oldURIs
// to newURI. All other bytes, fields and unknown wire values are preserved.
func rewriteTrajectoryMetadataWorkspaceURI(blob []byte, oldURIs []string, newURI string) ([]byte, bool, error) {
	if len(blob) == 0 {
		return nil, false, nil
	}
	if len(blob) > maxProtoBytes {
		return nil, false, fmt.Errorf("%w：blob 超过上限", errProtoMalformed)
	}
	targets := make([][]byte, 0, len(oldURIs))
	for _, u := range oldURIs {
		if u != "" {
			targets = append(targets, []byte(u))
		}
	}
	if len(targets) == 0 || newURI == "" {
		return blob, false, nil
	}
	return rewriteProtoBytes(blob, targets, []byte(newURI), 0)
}

type protoField struct {
	num      uint64
	wireType uint64
	raw      []byte // full field bytes including tag
	val      []byte // length-delimited payload for wireType 2
}

func parseProtoFields(buf []byte, depth int) ([]protoField, error) {
	if depth > maxProtoDepth {
		return nil, fmt.Errorf("%w：嵌套过深", errProtoMalformed)
	}
	var fields []protoField
	pos := 0
	for pos < len(buf) {
		if len(fields) >= maxProtoFields {
			return nil, fmt.Errorf("%w：字段数超过上限", errProtoMalformed)
		}
		start := pos
		tag, n := binary.Uvarint(buf[pos:])
		if n <= 0 {
			return nil, fmt.Errorf("%w：varint tag 无效", errProtoMalformed)
		}
		pos += n
		num := tag >> 3
		wt := tag & 7
		if num == 0 {
			return nil, fmt.Errorf("%w：field number 为 0", errProtoMalformed)
		}
		var val []byte
		switch wt {
		case 0: // varint
			_, vn := binary.Uvarint(buf[pos:])
			if vn <= 0 {
				return nil, fmt.Errorf("%w：varint 值无效", errProtoMalformed)
			}
			pos += vn
		case 1: // 64-bit
			if pos+8 > len(buf) {
				return nil, fmt.Errorf("%w：64-bit 字段截断", errProtoMalformed)
			}
			pos += 8
		case 2: // length-delimited
			length, ln := binary.Uvarint(buf[pos:])
			if ln <= 0 || length > uint64(len(buf)-pos-ln) {
				return nil, fmt.Errorf("%w：length-delimited 字段越界", errProtoMalformed)
			}
			pos += ln
			val = buf[pos : pos+int(length)]
			pos += int(length)
		case 5: // 32-bit
			if pos+4 > len(buf) {
				return nil, fmt.Errorf("%w：32-bit 字段截断", errProtoMalformed)
			}
			pos += 4
		default:
			return nil, fmt.Errorf("%w：不支持的 wire type %d", errProtoMalformed, wt)
		}
		fields = append(fields, protoField{
			num:      num,
			wireType: wt,
			raw:      buf[start:pos],
			val:      val,
		})
	}
	return fields, nil
}

func rewriteProtoBytes(buf []byte, oldTargets [][]byte, newVal []byte, depth int) ([]byte, bool, error) {
	fields, err := parseProtoFields(buf, depth)
	if err != nil {
		return nil, false, err
	}
	var out bytes.Buffer
	changed := false
	for _, f := range fields {
		if f.wireType != 2 {
			out.Write(f.raw)
			continue
		}
		matched := false
		for _, old := range oldTargets {
			if bytes.Equal(f.val, old) {
				matched = true
				break
			}
		}
		replacement := f.val
		if matched {
			replacement = newVal
			changed = true
		} else if containsAny(f.val, oldTargets) {
			if sub, subChanged, subErr := rewriteProtoBytes(f.val, oldTargets, newVal, depth+1); subErr == nil && subChanged {
				replacement = sub
				changed = true
			}
		}
		if !matched && bytes.Equal(replacement, f.val) {
			out.Write(f.raw)
			continue
		}
		tagBytes := binary.AppendUvarint(nil, (f.num<<3)|2)
		lenBytes := binary.AppendUvarint(nil, uint64(len(replacement)))
		out.Write(tagBytes)
		out.Write(lenBytes)
		out.Write(replacement)
	}
	if !changed {
		return buf, false, nil
	}
	return out.Bytes(), true, nil
}

func containsAny(haystack []byte, needles [][]byte) bool {
	for _, needle := range needles {
		if bytes.Contains(haystack, needle) {
			return true
		}
	}
	return false
}
