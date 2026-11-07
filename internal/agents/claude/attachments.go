package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	agentstate "agentrepo/internal/agentstate"
)

// ErrClaudeDependency blocks a Claude record that refers to a local attachment.
// The referenced file is not packaged, so a restored session would point at a
// file that does not exist on the target device.
var ErrClaudeDependency = errors.New("Claude 原生依赖缺失、不完整或尚未支持")

// claudeAttachmentTypes are the typed content objects that carry attachment
// sources. Only objects of these types are audited.
var claudeAttachmentTypes = map[string]bool{"image": true, "audio": true, "document": true}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// hasClaudeLocalAttachment reports whether one record contains a known
// structured local attachment shape at any depth. Only typed attachment objects
// are inspected, so ordinary text and tool output that merely mention a path
// are not blocked. A line that is not valid JSON returns false: the export scan
// already counts it as malformed and keeps its bytes, as before this audit.
func hasClaudeLocalAttachment(payload []byte) bool {
	var value any
	if json.Unmarshal(payload, &value) != nil {
		return false
	}
	return visitClaudeValue(value)
}

func visitClaudeValue(v any) bool {
	switch v := v.(type) {
	case []any:
		for _, child := range v {
			if visitClaudeValue(child) {
				return true
			}
		}
	case map[string]any:
		if isClaudeAttachmentBlock(v) && !allowedClaudeAttachment(v) {
			return true
		}
		for _, child := range v {
			if visitClaudeValue(child) {
				return true
			}
		}
	}
	return false
}

// isClaudeAttachmentBlock selects an image, audio or document object that has a
// source or a path member. A bare typed object with neither is not an
// attachment reference.
func isClaudeAttachmentBlock(m map[string]any) bool {
	kind, _ := m["type"].(string)
	if !claudeAttachmentTypes[kind] {
		return false
	}
	_, hasSource := m["source"]
	return hasSource || hasLocalPathMember(m)
}

func hasLocalPathMember(m map[string]any) bool {
	_, path := m["path"]
	_, filePath := m["filePath"]
	return path || filePath
}

// allowedClaudeAttachment accepts inline base64 data, inline text, nested content
// and http(s) URL sources. Every other shape is a reference: a file source, a
// path member, a non-object source, an unknown source type or a non-http URL.
// Remote URLs are copied unchanged and never fetched.
func allowedClaudeAttachment(m map[string]any) bool {
	if hasLocalPathMember(m) {
		return false
	}
	source, ok := m["source"].(map[string]any)
	if !ok || hasLocalPathMember(source) {
		return false
	}
	kind, _ := source["type"].(string)
	switch kind {
	case "base64", "text", "content":
		return true
	case "url":
		raw, _ := source["url"].(string)
		return strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://")
	default:
		return false
	}
}

// attachmentBlocked names only the record kind and line number. The error never
// carries the referenced path, because that path may name a private file.
func attachmentBlocked(label string, line int) error {
	return fmt.Errorf("%w：%s第 %d 行引用外部本地附件", ErrClaudeDependency, label, line)
}

// auditSessionAttachments checks every transcript that Export uploads: the main
// record and each subagent transcript. It runs inside SourceCWD, which Export
// calls before any upload, so a blocked session never leaves the device.
// Companion files other than subagent transcripts are not audited here.
func auditSessionAttachments(layout agentstate.Layout) error {
	if err := auditTranscriptFile(layout.MainFile, "主记录"); err != nil {
		return err
	}
	companions, _, err := collectCompanions(layout.SessionDir, layout.ProjectDir, layout.SessionID)
	if err != nil {
		return err
	}
	for _, f := range companions {
		if f.Kind != agentstate.KindSubagentTranscript {
			continue
		}
		if err := auditTranscriptFile(f.NativePath, "子代理记录"); err != nil {
			return err
		}
	}
	return nil
}

func auditTranscriptFile(path, label string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("无法读取 Claude %s", label)
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64<<10)
	for line := 1; ; line++ {
		raw, err := agentstate.ReadLine(reader)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if errors.Is(err, agentstate.ErrOversizedRecord) {
				return err
			}
			return fmt.Errorf("无法读取 Claude %s", label)
		}
		payload, _ := agentstate.SplitTerminator(raw)
		payload = bytes.TrimPrefix(payload, utf8BOM)
		if hasClaudeLocalAttachment(payload) {
			return attachmentBlocked(label, line)
		}
	}
}

// claudeAttachmentRef is one structured local reference found in a record. The
// pointer is relative to the record object and points at the exact string that
// a v2 restore may rewrite.
type claudeAttachmentRef struct {
	Record    int
	Pointer   string
	Value     string
	Type      string // image, audio or document
	Supported bool   // image/audio path variants only
}

// claudeAttachmentRefs walks one record and returns every structured local
// reference. Only typed objects are inspected; ordinary text is never parsed
// for paths. Malformed JSON yields no references: the export scan already keeps
// those bytes unchanged.
func claudeAttachmentRefs(payload []byte) ([]claudeAttachmentRef, error) {
	var refs []claudeAttachmentRef
	err := agentstate.WalkJSONPointers(payload, func(pointer string, value any) bool {
		block, ok := value.(map[string]any)
		if !ok {
			return false
		}
		typ, _ := block["type"].(string)
		if !claudeAttachmentTypes[typ] || !isClaudeAttachmentBlock(block) {
			return false
		}
		if allowedClaudeAttachment(block) {
			return false
		}
		ref := claudeAttachmentRef{Pointer: pointer, Type: typ}
		if hasLocalPathMember(block) {
			// path and filePath together are ambiguous; neither can be declared
			// as the single rewritten value.
			if _, hasPath := block["path"]; hasPath {
				if _, hasFilePath := block["filePath"]; hasFilePath {
					refs = append(refs, ref)
					return false
				}
				ref.Pointer = pointer + "/path"
				ref.Value, ref.Supported = block["path"].(string)
				refs = append(refs, ref)
				return false
			}
			ref.Pointer = pointer + "/filePath"
			ref.Value, ref.Supported = block["filePath"].(string)
			refs = append(refs, ref)
			return false
		}
		source, ok := block["source"].(map[string]any)
		if !ok {
			refs = append(refs, ref)
			return false
		}
		if sourceType, _ := source["type"].(string); sourceType != "file" {
			refs = append(refs, ref)
			return false
		}
		ref.Pointer = pointer + "/source/path"
		ref.Value, ref.Supported = source["path"].(string)
		refs = append(refs, ref)
		return false
	})
	if err != nil {
		// The line is malformed JSON: keep the pre-v2 policy and make no claim.
		return nil, nil
	}
	return refs, nil
}

// scanClaudeAttachmentRefs reads every line of one transcript and returns the
// references with their zero-based physical line index.
func scanClaudeAttachmentRefs(ctx context.Context, path, label string) ([]claudeAttachmentRef, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("无法读取 Claude %s", label)
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64<<10)
	var out []claudeAttachmentRef
	for record := 0; ; record++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := agentstate.ReadLine(reader)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			if errors.Is(err, agentstate.ErrOversizedRecord) {
				return nil, err
			}
			return nil, fmt.Errorf("无法读取 Claude %s", label)
		}
		payload, _ := agentstate.SplitTerminator(raw)
		payload = bytes.TrimPrefix(payload, utf8BOM)
		refs, err := claudeAttachmentRefs(payload)
		if err != nil {
			return nil, fmt.Errorf("%w：%s第 %d 行无法解析", ErrClaudeDependency, label, record+1)
		}
		for i := range refs {
			refs[i].Record = record
		}
		out = append(out, refs...)
	}
}

// DiscoverAttachments implements the engine's optional v2 closure interface.
// Every known image/audio path variant is declared with its exact pointer and
// source value; every other local reference (documents, non-file sources,
// ambiguous path members) fails closed.
func (State) DiscoverAttachments(ctx context.Context, layout agentstate.Layout, files []agentstate.SourceFile) ([]agentstate.AttachmentRefSource, error) {
	var out []agentstate.AttachmentRefSource
	for _, file := range files {
		label := ""
		switch file.Kind {
		case agentstate.KindTranscript:
			label = "主记录"
		case agentstate.KindSubagentTranscript:
			label = "子代理记录"
		default:
			continue
		}
		refs, err := scanClaudeAttachmentRefs(ctx, file.NativePath, label)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			if !ref.Supported || (ref.Type != "image" && ref.Type != "audio") {
				return nil, fmt.Errorf("%w：%w：%s第 %d 行引用尚不支持的本地附件",
					ErrClaudeDependency, agentstate.ErrAttachmentUnsupported, label, ref.Record+1)
			}
			out = append(out, agentstate.AttachmentRefSource{
				Transcript: file.Logical,
				Record:     ref.Record,
				Pointer:    ref.Pointer,
				Value:      ref.Value,
				Kind:       ref.Type,
			})
		}
	}
	return out, nil
}

// SourceCWDWithAttachments resolves the source cwd after discovery declared the
// attachment closure. Discovery already blocked unknown reference shapes, so
// the default-deny audit of SourceCWD is not repeated here.
func (State) SourceCWDWithAttachments(scans map[string]agentstate.Scan, layout agentstate.Layout, sourceOS string, _ []agentstate.AttachmentRefSource) (string, error) {
	return chooseSourceCWD(scans, layout.ProjectDir, sourceOS)
}
