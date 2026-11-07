package agentstate

import (
	"context"
	"fmt"
	"os"
	"sort"
)

// attachmentObject is one deduplicated attachment object in a package. The
// file entry and the manifest declaration are derived from it.
type attachmentObject struct {
	Path   string
	Kind   string
	MIME   string
	Size   int64
	SHA256 string
}

// preparedAttachments is the complete v2 closure captured before any upload.
// Every source was read exactly once and snapshotted; the manifest is only
// published after rechecking these sources.
type preparedAttachments struct {
	sources         []*attachmentSource
	objects         []attachmentObject
	refs            []AttachmentReference
	objectSnapshots map[string]string // attachment logical path -> snapshot file
}

func (p *preparedAttachments) cleanup() {
	for _, source := range p.sources {
		if source.Snapshot != "" {
			_ = os.Remove(source.Snapshot)
		}
	}
}

// prepareAttachments validates every discovered reference against the explicit
// policy and captures its bytes in one pass. It performs no upload: a caller
// that blocks here leaves the device with no partial package.
func (e *Engine) prepareAttachments(ctx context.Context, sessionID string, adapter Adapter, files []SourceFile, refs []AttachmentRefSource) (*preparedAttachments, error) {
	prepared := &preparedAttachments{objectSnapshots: map[string]string{}}
	if len(refs) == 0 {
		return prepared, nil
	}
	if !e.attachments.enabled {
		return nil, fmt.Errorf("%w：引擎未启用附件闭包", ErrAttachmentPolicy)
	}
	if e.attachments.readOnly {
		return nil, fmt.Errorf("%w：只读能力引擎不能导出原生状态包", ErrAttachmentReadOnly)
	}
	if len(refs) > e.attachments.maxCount {
		return nil, fmt.Errorf("%w：附件引用数量超过上限", ErrAttachmentPolicy)
	}
	fileKinds := make(map[string]string, len(files))
	for _, file := range files {
		fileKinds[file.Logical] = file.Kind
	}
	type refKey struct {
		transcript string
		record     int
		pointer    string
	}
	seenRefs := make(map[refKey]bool, len(refs))
	sourceByRaw := make(map[string]*attachmentSource, len(refs))
	objectPathByDigest := make(map[string]string, len(refs))
	var totalBytes int64
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			prepared.cleanup()
			return nil, err
		}
		kind, ok := fileKinds[ref.Transcript]
		if !ok || !adapter.Transforms(kind) {
			prepared.cleanup()
			return nil, fmt.Errorf("%w：附件引用不在可重写转录内", ErrAttachmentUnsupported)
		}
		if ref.Kind != "image" && ref.Kind != "audio" {
			prepared.cleanup()
			return nil, fmt.Errorf("%w：附件类型不受支持", ErrAttachmentUnsupported)
		}
		if err := ValidateJSONPointer(ref.Pointer); err != nil || ref.Value == "" {
			prepared.cleanup()
			return nil, fmt.Errorf("%w：附件引用表无效", ErrAttachmentUnsupported)
		}
		key := refKey{transcript: ref.Transcript, record: ref.Record, pointer: ref.Pointer}
		if seenRefs[key] {
			prepared.cleanup()
			return nil, fmt.Errorf("%w：附件引用重复", ErrAttachmentUnsupported)
		}
		seenRefs[key] = true

		source, ok := sourceByRaw[ref.Value]
		if !ok {
			var err error
			source, err = e.attachments.snapshotAttachment(ctx, ref.Value)
			if err != nil {
				prepared.cleanup()
				return nil, err
			}
			sourceByRaw[ref.Value] = source
			prepared.sources = append(prepared.sources, source)
		}
		if kind, ok := attachmentKind(source.MIME); !ok || kind != ref.Kind {
			prepared.cleanup()
			return nil, fmt.Errorf("%w：附件扩展名与原生引用类型不一致", ErrAttachmentUnsupported)
		}
		objectKey := source.Digest + "/" + source.MIME
		objectPath, ok := objectPathByDigest[objectKey]
		if !ok {
			if len(prepared.objects) >= e.attachments.maxCount {
				prepared.cleanup()
				return nil, fmt.Errorf("%w：附件对象数量超过上限", ErrAttachmentPolicy)
			}
			totalBytes += source.Size
			if totalBytes > e.attachments.maxTotalBytes {
				prepared.cleanup()
				return nil, fmt.Errorf("%w：附件总量超过上限", ErrAttachmentTooLarge)
			}
			objectPath = attachmentLogicalPath(sessionID, source.Digest, source.Ext)
			prepared.objects = append(prepared.objects, attachmentObject{
				Path:   objectPath,
				Kind:   ref.Kind,
				MIME:   source.MIME,
				Size:   source.Size,
				SHA256: source.Digest,
			})
			objectPathByDigest[objectKey] = objectPath
			prepared.objectSnapshots[objectPath] = source.Snapshot
		}
		prepared.refs = append(prepared.refs, AttachmentReference{
			Transcript: ref.Transcript,
			Record:     ref.Record,
			Pointer:    ref.Pointer,
			Value:      ref.Value,
			Attachment: objectPath,
		})
	}
	sort.Slice(prepared.objects, func(i, j int) bool { return prepared.objects[i].Path < prepared.objects[j].Path })
	sort.Slice(prepared.refs, func(i, j int) bool {
		a, b := prepared.refs[i], prepared.refs[j]
		if a.Transcript != b.Transcript {
			return a.Transcript < b.Transcript
		}
		if a.Record != b.Record {
			return a.Record < b.Record
		}
		return a.Pointer < b.Pointer
	})
	return prepared, nil
}

// attachmentFiles renders the file entries that travel through the CAS for the
// declared attachment objects.
func (p *preparedAttachments) attachmentFiles() []File {
	if p == nil || len(p.objects) == 0 {
		return nil
	}
	files := make([]File, 0, len(p.objects))
	for _, object := range p.objects {
		files = append(files, File{Path: object.Path, Kind: KindAttachment, SHA256: object.SHA256})
	}
	return files
}

// recheck proves every native source still carries the exact snapshot bytes.
func (p *preparedAttachments) recheck(ctx context.Context, policy attachmentPolicy) error {
	for _, source := range p.sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := policy.recheckAttachmentSource(ctx, source); err != nil {
			return err
		}
	}
	return nil
}
