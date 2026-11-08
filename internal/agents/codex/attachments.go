package codex

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	agentstate "agentrepo/internal/agentstate"
)

// codexAttachmentRef is one structured local reference in a Codex record. The
// pointer addresses the exact string value relative to the record object.
type codexAttachmentRef struct {
	Record    int
	Pointer   string
	Value     string
	Kind      string // image or audio
	Supported bool   // local_image/local_audio with a string path
}

// codexAttachmentRefs walks one record and returns its structured local
// references. Only typed objects are inspected; ordinary text is never parsed
// for paths. Unknown shapes are returned as unsupported so a v2 export blocks
// them instead of guessing.
func codexAttachmentRefs(data []byte) ([]codexAttachmentRef, error) {
	var refs []codexAttachmentRef
	err := agentstate.WalkJSONPointers(data, func(pointer string, value any) bool {
		object, ok := value.(map[string]any)
		if !ok {
			return false
		}
		switch object["type"] {
		case "local_image", "local_audio":
			kind := "image"
			if object["type"] == "local_audio" {
				kind = "audio"
			}
			ref := codexAttachmentRef{Pointer: pointer + "/path", Kind: kind}
			ref.Value, ref.Supported = object["path"].(string)
			refs = append(refs, ref)
		case "input_image":
			if allowedCodexImageURL(object["image_url"]) {
				return false
			}
			refs = append(refs, codexAttachmentRef{Pointer: pointer + "/image_url", Kind: "image"})
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return refs, nil
}

// codexUndeclaredAttachment reports whether a record carries a structured local
// reference that is not exactly declared. A malformed record fails closed.
func codexUndeclaredAttachment(data []byte, declared []agentstate.AttachmentRewrite) bool {
	allowed := make(map[string]string, len(declared))
	for _, rewrite := range declared {
		allowed[rewrite.Pointer] = rewrite.SourceValue
	}
	refs, err := codexAttachmentRefs(data)
	if err != nil {
		return true
	}
	for _, ref := range refs {
		if value, ok := allowed[ref.Pointer]; ok && ref.Supported && value == ref.Value {
			continue
		}
		return true
	}
	return false
}

// DiscoverAttachments implements the engine's optional v2 closure interface. It
// scans every rewritable Codex file of the collected chain, including history
// bases, and declares only known local image/audio path variants. Any other
// local reference fails closed before the first upload.
func (State) DiscoverAttachments(ctx context.Context, _ agentstate.Layout, files []agentstate.SourceFile) ([]agentstate.AttachmentRefSource, error) {
	var out []agentstate.AttachmentRefSource
	state := State{}
	for _, file := range files {
		if !state.Transforms(file.Kind) {
			continue
		}
		refs, err := scanCodexAttachmentRefs(ctx, file.NativePath)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			if !ref.Supported {
				return nil, fmt.Errorf("%w：%w：Codex 第 %d 行引用尚不支持的本地附件",
					ErrCodexDependency, agentstate.ErrAttachmentUnsupported, ref.Record+1)
			}
			out = append(out, agentstate.AttachmentRefSource{
				Transcript: file.Logical,
				Record:     ref.Record,
				Pointer:    ref.Pointer,
				Value:      ref.Value,
				Kind:       ref.Kind,
			})
		}
	}
	return out, nil
}

func scanCodexAttachmentRefs(ctx context.Context, path string) ([]codexAttachmentRef, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("无法读取 Codex 原生记录")
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64<<10)
	var out []codexAttachmentRef
	for record := 0; ; record++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := agentstate.ReadLine(reader)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			if errors.Is(err, agentstate.ErrOversizedRecord) {
				return nil, err
			}
			return nil, fmt.Errorf("无法读取 Codex 原生记录")
		}
		payload, _ := agentstate.SplitTerminator(line)
		if record == 0 {
			payload = bytes.TrimPrefix(payload, []byte{0xef, 0xbb, 0xbf})
		}
		if len(payload) == 0 {
			continue
		}
		refs, err := codexAttachmentRefs(payload)
		if err != nil {
			return nil, fmt.Errorf("%w：Codex 第 %d 行无法解析", ErrCodexDependency, record+1)
		}
		for i := range refs {
			refs[i].Record = record
		}
		out = append(out, refs...)
	}
}

// SourceCWDWithAttachments resolves the source cwd after discovery declared the
// closure. Declared references are verified against the main transcript; any
// other local reference still blocks.
func (State) SourceCWDWithAttachments(_ map[string]agentstate.Scan, layout agentstate.Layout, sourceOS string, refs []agentstate.AttachmentRefSource) (string, error) {
	file, err := os.Open(layout.MainFile)
	if err != nil {
		return "", err
	}
	defer file.Close()
	opts := agentstate.RewriteOptions{
		SessionID:      layout.SessionID,
		SourceOS:       sourceOS,
		AttachmentMode: agentstate.AttachmentAllowDeclared,
	}
	for _, ref := range refs {
		opts.Attachments = append(opts.Attachments, agentstate.AttachmentRewrite{
			Record:      ref.Record,
			Pointer:     ref.Pointer,
			SourceValue: ref.Value,
		})
	}
	meta, _, err := processCodexRollout(context.Background(), io.Discard, file, opts)
	if err != nil {
		return "", err
	}
	return meta.CWD, nil
}
