// Package livesync plans and persists the low-bandwidth live uploads of a
// Runner: a redacted history projection and event deltas. Nothing here writes
// canonical lineage history. Every object is a content-addressed blob that the
// Hub stores under a kind name; the Hub's history head and recoverability never
// change because of these objects.
package livesync

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"agentrepo/internal/sessions"
	builtinredact "agentrepo/internal/sessions/redact"
)

const (
	// ProjectionSchema versions the projection envelope.
	ProjectionSchema = "history-projection/v1"
	// ProjectionKind is the CAS kind for projection envelopes.
	ProjectionKind = "history-projection"
	// ProjectionMode is fixed. A projection is for remote viewing, search and
	// resend after a disconnect; it is never restorable.
	ProjectionMode = "history-only"
	// MaxProjectionRecords bounds one envelope so one ACK covers a bounded span.
	MaxProjectionRecords = 256
	// MaxProjectionBytes bounds the raw bytes covered by one envelope.
	MaxProjectionBytes = 512 * 1024
)

var (
	// ErrNeedFullRead means the source was replaced or truncated, so the
	// projection must restart at offset 0. The caller re-reads and plans again.
	ErrNeedFullRead = errors.New("投影需要从偏移 0 重新读取")
	// ErrProjectionGap means records are not contiguous from the expected offset.
	ErrProjectionGap = errors.New("投影记录不连续")
	// ErrProjectionAckMismatch means an ACK does not follow the local position.
	ErrProjectionAckMismatch = errors.New("投影确认与本地位置不一致")
)

// ProjectionHead is a position in the projection of one native transcript.
// Head chains the raw record hashes, so the same records always give the same head.
type ProjectionHead struct {
	Offset  int64  `json:"offset"`
	Records int64  `json:"records"`
	Head    string `json:"head"`
}

// ProjectionState is the sender's durable position for one source. Generation
// rises every time the source is replaced, truncated or compressed and the
// projection restarts from offset 0.
type ProjectionState struct {
	SourceKey    string `json:"sourceKey"`
	Generation   int64  `json:"generation"`
	FileHeadHash string `json:"fileHeadHash"`
	// Identity is the file identity the position was acknowledged against.
	Identity string `json:"identity,omitempty"`
	// PrefixSHA256 is the SHA-256 of the acknowledged bytes [0, Offset).
	PrefixSHA256 string `json:"prefixSha256,omitempty"`
	ProjectionHead
}

// SourceRecord is one complete native JSONL record. Messages must already be
// redacted; Raw is hashed as received, before any redaction.
type SourceRecord struct {
	Offset    int64
	EndOffset int64
	// RawHash is the SHA-256 of the complete record bytes, newline included.
	// The reader computes it while streaming, so a huge record is hashed in full
	// even when Raw holds only a prefix for decoding. Empty means hash Raw.
	RawHash string
	Raw     []byte
	// EndProof is local-only SHA state for the exact parsed prefix ending at
	// EndOffset. Binary hash state may contain a trailing raw block: never
	// serialize it into any publish manifest or public response.
	EndProof *PrefixProof `json:"-"`
	// Omitted marks a record longer than the decode head. It keeps its offset and
	// hash, and it carries no text.
	Omitted bool
	// Messages are the already filtered, redacted texts to project.
	Messages []sessions.SyncedMessage
}

// ProjectionRecord is one record in an envelope.
type ProjectionRecord struct {
	RecordID  string                   `json:"recordId"`
	Offset    int64                    `json:"offset"`
	EndOffset int64                    `json:"endOffset"`
	RawHash   string                   `json:"rawHash"`
	Omitted   bool                     `json:"omitted,omitempty"`
	Messages  []sessions.SyncedMessage `json:"messages"`
}

// ProjectionBatch is the envelope uploaded as one CAS object. The fixed fields
// tell any reader that the object cannot advance canonical history or prove
// recoverability.
type ProjectionBatch struct {
	Schema      string `json:"schema"`
	Mode        string `json:"mode"`
	Canonical   bool   `json:"canonical"`
	Recoverable bool   `json:"recoverable"`
	BatchID     string `json:"batchId"`
	SourceKey   string `json:"sourceKey"`
	Generation  int64  `json:"generation"`
	FileHead    string `json:"fileHeadHash"`
	Rebase      bool   `json:"rebase"`
	// Identity and PrefixSHA256 describe the source at End. The caller computes
	// them from the native bytes, so ACK can store them with the position.
	Identity     string `json:"identity,omitempty"`
	PrefixSHA256 string `json:"prefixSha256,omitempty"`
	// Fence is the authority this envelope was planned under. A replay after the
	// lease, epoch or runtime changed must be discarded, never sent.
	Fence   Fence              `json:"fence"`
	Start   ProjectionHead     `json:"start"`
	End     ProjectionHead     `json:"end"`
	Records []ProjectionRecord `json:"records"`
}

// PlanProjection plans the next envelope after state. records are complete
// native records starting at state.Offset. When the source was replaced,
// truncated or the state is new, records must start at offset 0, or the function
// returns ErrNeedFullRead. Records that the state already covers are skipped, so
// planning the same input again is idempotent. A batch with no records means
// there is nothing new to send.
func PlanProjection(state ProjectionState, fileHead string, size int64, records []SourceRecord, redact func(string) string) (ProjectionBatch, error) {
	return PlanProjectionChecked(state, fileHead, true, size, records, redact)
}

// PlanProjectionChecked is PlanProjection with the source identity and the
// acknowledged prefix verified by the caller. identityOK false forces a rebase:
// a replaced, truncated or same-size rewritten source restarts at generation+1.
func PlanProjectionChecked(state ProjectionState, fileHead string, identityOK bool, size int64, records []SourceRecord, redact func(string) string) (ProjectionBatch, error) {
	rebase := state.Generation == 0 ||
		!identityOK ||
		(state.FileHeadHash != "" && fileHead != state.FileHeadHash) ||
		size < state.Offset
	base := state
	if rebase {
		base = ProjectionState{SourceKey: state.SourceKey, Generation: state.Generation + 1, FileHeadHash: fileHead}
		if len(records) > 0 && records[0].Offset != 0 {
			return ProjectionBatch{}, ErrNeedFullRead
		}
	}
	batch := ProjectionBatch{
		Schema: ProjectionSchema, Mode: ProjectionMode, Canonical: false, Recoverable: false,
		SourceKey: base.SourceKey, Generation: base.Generation, FileHead: fileHead, Rebase: rebase,
		Start: base.ProjectionHead, End: base.ProjectionHead,
	}
	rawBytes := 0
	expected := base.Offset
	for _, rec := range records {
		if !rebase && rec.Offset < base.Offset {
			continue
		}
		size := rec.EndOffset - rec.Offset
		if rec.Offset != expected || size <= 0 {
			return ProjectionBatch{}, ErrProjectionGap
		}
		// The first record of a batch is always taken, even when it alone is larger
		// than the byte limit. Otherwise an oversized line would block the cursor
		// forever. Such a record is projected as omitted, with its hash intact.
		if len(batch.Records) >= MaxProjectionRecords || (len(batch.Records) > 0 && int64(rawBytes)+size > MaxProjectionBytes) {
			break
		}
		rawHash := rec.RawHash
		if rawHash == "" {
			rawHash = sha256Hex(rec.Raw)
		}
		out := ProjectionRecord{
			RecordID:  digest(base.SourceKey, fmt.Sprint(base.Generation), fmt.Sprint(rec.Offset), rawHash),
			Offset:    rec.Offset,
			EndOffset: rec.EndOffset,
			RawHash:   rawHash,
			Omitted:   rec.Omitted,
			Messages:  redactMessages(rec.Messages, redact),
		}
		batch.Records = append(batch.Records, out)
		rawBytes += int(size)
		expected = rec.EndOffset
		batch.End = ProjectionHead{Offset: rec.EndOffset, Records: batch.End.Records + 1, Head: chain(batch.End.Head, rawHash)}
	}
	if len(batch.Records) == 0 && !rebase {
		return batch, nil
	}
	batch.BatchID = digest(batch.SourceKey, fmt.Sprint(batch.Generation), batch.Start.Head, fmt.Sprint(batch.Start.Offset), batch.End.Head, fmt.Sprint(batch.End.Offset), fileHead)
	return batch, nil
}

// Empty reports whether a planned batch has nothing to send.
func (b ProjectionBatch) Empty() bool { return len(b.Records) == 0 && !b.Rebase }

// ApplyAck moves state to the batch end after the Hub confirmed the envelope.
// Replaying an ACK for the same end is a no-op. An ACK that does not start at
// the local position is rejected, so a stale batch cannot move the cursor.
func ApplyAck(state ProjectionState, b ProjectionBatch) (ProjectionState, error) {
	if b.Empty() {
		return state, nil
	}
	if b.Generation == state.Generation && state.ProjectionHead == b.End && state.FileHeadHash == b.FileHead {
		return state, nil
	}
	fromRebase := b.Rebase && state.Generation+1 == b.Generation
	fromStart := state.Generation == b.Generation && state.ProjectionHead == b.Start
	if !fromRebase && !fromStart {
		return state, ErrProjectionAckMismatch
	}
	return ProjectionState{SourceKey: b.SourceKey, Generation: b.Generation, FileHeadHash: b.FileHead, Identity: b.Identity, PrefixSHA256: b.PrefixSHA256, ProjectionHead: b.End}, nil
}

// Marshal returns the canonical bytes of an envelope. Equal batches always
// produce equal bytes, which keeps replays byte-identical.
func (b ProjectionBatch) Marshal() ([]byte, error) {
	return json.Marshal(b)
}

func redactMessages(in []sessions.SyncedMessage, redact func(string) string) []sessions.SyncedMessage {
	out := make([]sessions.SyncedMessage, len(in))
	copy(out, in)
	for i := range out {
		out[i].Text = builtinredact.Text(out[i].Text)
		out[i].Meta = builtinredact.Structured(out[i].Meta)
		if redact != nil {
			out[i].Text = redact(out[i].Text)
			out[i].Meta = redactMeta(out[i].Meta, redact)
		}
		// Callers may supply an expanding custom redactor, or messages loaded
		// from a durable retry. Recheck the complete serialized card here too.
		out[i] = fitStructuredProjection(out[i])
	}
	return out
}

// redactMeta applies the caller's redactor to every free-text field of the GUI
// metadata. Without it a secret inside a tool summary or a diff preview would
// reach the Hub even though the same text is masked everywhere else.
func redactMeta(meta *sessions.StructuredMeta, redact func(string) string) *sessions.StructuredMeta {
	if meta == nil {
		return nil
	}
	copied := *meta
	copied.Summary = redact(copied.Summary)
	copied.ToolName = redact(copied.ToolName)
	if meta.Files != nil {
		copied.Files = make([]sessions.DiffFileSummary, len(meta.Files))
		for i, file := range meta.Files {
			copied.Files[i] = file
			copied.Files[i].Path = redact(file.Path)
			copied.Files[i].Preview = redact(file.Preview)
		}
	}
	if meta.Plan != nil {
		copied.Plan = make([]sessions.PlanStep, len(meta.Plan))
		for i, step := range meta.Plan {
			copied.Plan[i] = sessions.PlanStep{Step: redact(step.Step), Status: step.Status}
		}
	}
	if meta.Questions != nil {
		copied.Questions = make([]sessions.QuestionItem, len(meta.Questions))
		for i, question := range meta.Questions {
			options := make([]string, len(question.Options))
			for j, option := range question.Options {
				options[j] = redact(option)
			}
			copied.Questions[i] = sessions.QuestionItem{
				Header: redact(question.Header), Prompt: redact(question.Prompt), Options: options,
			}
		}
	}
	return &copied
}

func chain(prev, rawHash string) string {
	return sha256Hex([]byte(prev + "\n" + rawHash))
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// digest hashes parts as a JSON array so that field boundaries are unambiguous.
func digest(parts ...string) string {
	raw, _ := json.Marshal(parts)
	return sha256Hex(raw)
}
