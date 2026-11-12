package livesync

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"strings"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/redact"
)

// ReadLimits bounds one projection read.
type ReadLimits struct {
	MaxRecords int
	// MaxBytes stops the read once this many bytes are covered. The first record
	// is always included so a single huge line cannot stall the projection.
	MaxBytes int64
	// HeadBytes is how much of each record is kept for decoding. Records longer
	// than this are hashed in full but are not decoded.
	HeadBytes int
}

// DecodeFunc turns one record head into projectable messages. It is not called
// for truncated records.
type DecodeFunc func(head []byte) []sessions.Message

// ReadRawRecords streams complete newline-terminated records from path starting
// at from, which must be a record boundary. Each record's hash covers its full
// bytes, including empty lines and lines longer than the decode head. A final
// line without its newline is incomplete and is left for a later read.
func ReadRawRecords(ctx context.Context, path string, from int64, lim ReadLimits, decode DecodeFunc) ([]SourceRecord, error) {
	if from < 0 || lim.MaxRecords <= 0 || lim.MaxBytes <= 0 || lim.HeadBytes <= 0 {
		return nil, fmt.Errorf("投影读取参数无效")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if from > info.Size() {
		return nil, ErrPrefixShort
	}
	return readRawRecordsFrom(ctx, io.NewSectionReader(file, from, info.Size()-from), from, lim, decode, nil)
}

// ReadRawRecordsHashed reads from an already opened/size-bounded source that
// starts at from. The caller must have strictly verified prefix on that same
// source; an old persisted hash state is not proof of a mutable file. Per-record
// EndProof snapshots describe EXACTLY the bytes used by this parse, not a later
// independent read. Empty prefix is allowed with a zero proof when from==0.
func ReadRawRecordsHashed(ctx context.Context, src io.Reader, from int64, lim ReadLimits, decode DecodeFunc, prefix PrefixProof) ([]SourceRecord, error) {
	h := sha256.New()
	if len(prefix.Hasher) > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(prefix.Hasher); err != nil {
			return nil, fmt.Errorf("%w: invalid prefix hash state", ErrPrefixInvalid)
		}
		if sumHex(h) != prefix.SHA256 {
			return nil, fmt.Errorf("%w: prefix digest and hash state differ", ErrPrefixInvalid)
		}
	} else if from != 0 || prefix.SHA256 != "" {
		return nil, fmt.Errorf("%w: verified prefix state required", ErrPrefixInvalid)
	}
	if from == 0 && sumHex(h) != sumHex(sha256.New()) {
		return nil, fmt.Errorf("%w: nonempty initial state", ErrPrefixInvalid)
	}
	out, err := readRawRecordsFrom(ctx, src, from, lim, decode, h)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func readRawRecordsFrom(ctx context.Context, src io.Reader, from int64, lim ReadLimits, decode DecodeFunc, prefix hash.Hash) ([]SourceRecord, error) {
	if src == nil || from < 0 || lim.MaxRecords <= 0 || lim.MaxBytes <= 0 || lim.HeadBytes <= 0 {
		return nil, fmt.Errorf("投影读取参数无效")
	}
	br := bufio.NewReaderSize(src, 64<<10)
	var out []SourceRecord
	var consumed int64
	offset := from
	for len(out) < lim.MaxRecords && (consumed < lim.MaxBytes || len(out) == 0) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		rec, n, complete, err := readOneRecord(ctx, br, lim.HeadBytes, prefix)
		if err != nil {
			return out, err
		}
		if !complete {
			break
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if n < 0 || offset > math.MaxInt64-n {
			return out, ErrPrefixInvalid
		}
		rec.Offset = offset
		rec.EndOffset = offset + n
		if prefix != nil {
			proof, err := snapshotPrefix(prefix)
			if err != nil {
				return out, err
			}
			rec.EndProof = &proof
		}
		rec.Omitted = n > int64(lim.HeadBytes)
		if !rec.Omitted && decode != nil {
			rec.Messages = projectable(decode(rec.Raw))
		}
		out = append(out, rec)
		offset += n
		consumed += n
	}
	return out, nil
}

// readOneRecord reads one line. It returns the hashed bytes, the number of bytes
// read and whether the line ended with a newline. Only the first headBytes are
// kept in Raw. The full line is hashed as it streams.
func readOneRecord(ctx context.Context, br *bufio.Reader, headBytes int, prefix hash.Hash) (SourceRecord, int64, bool, error) {
	h := sha256.New()
	var head []byte
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return SourceRecord{}, n, false, err
		}
		chunk, err := br.ReadSlice('\n')
		h.Write(chunk)
		if prefix != nil {
			prefix.Write(chunk)
		}
		n += int64(len(chunk))
		if room := headBytes - len(head); room > 0 {
			take := len(chunk)
			if take > room {
				take = room
			}
			head = append(head, chunk[:take]...)
		}
		if err == nil {
			return SourceRecord{RawHash: fmt.Sprintf("%x", h.Sum(nil)), Raw: head}, n, true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return SourceRecord{}, n, false, nil
		}
		return SourceRecord{}, n, false, err
	}
}

// Bounds for one projected block. A tool card is metadata plus a short excerpt;
// it must never turn a 200 KiB tool result into bandwidth.
const (
	projectionTextBytes          = 1 << 10
	projectionResultBytes        = 512
	projectionSummaryBytes       = 200
	projectionPreviewLines       = 20
	maxStructuredProjectionBytes = 2 << 10
)

// compactForProjection is the low-bandwidth view of one decoded record.
//
// Unstructured text (a Hub-era row or a record an older adapter wrote) keeps the
// original rule: only user and assistant prose is projected, so unknown tool
// output never leaves the host. A record that carries StructuredMeta is projected
// as a compact card: correlation ID, tool name, bounded summary, bounded diff
// preview and omitted-output flags. The body stays on the host and is read from
// canonical history or the terminal on demand.
func compactForProjection(in []sessions.Message) []sessions.SyncedMessage {
	var out []sessions.SyncedMessage
	for _, raw := range in {
		// App decoders deliberately return raw messages. Redact the complete
		// body and metadata before any clipping can remove secret delimiters.
		m := redact.Message(raw)
		if m.Meta == nil {
			if (m.Role == "user" || m.Role == "assistant") && m.Text != "" {
				out = append(out, sessions.SyncedMessage{Role: m.Role, Kind: "text", Text: m.Text, Timestamp: m.Time})
			}
			continue
		}
		meta := compactMeta(m.Meta)
		entry := sessions.SyncedMessage{Role: m.Role, Kind: "block", Timestamp: m.Time, Meta: meta}
		switch m.Meta.Kind {
		case sessions.BlockPlan, sessions.BlockQuestion:
			// The metadata already carries the whole payload.
		case sessions.BlockToolResult:
			entry.Kind = "tool_result"
			var omitted bool
			if meta.CallID != "" {
				entry.Text, omitted = clampResult(m.Text)
			} else {
				// A result without a tool-use correlation is untrusted legacy
				// output. Keep only the card metadata and never project its body.
				omitted = m.Text != ""
			}
			meta.BodyOmitted = meta.BodyOmitted || omitted
		case sessions.BlockSystemNotice:
			entry.Kind = "notice"
			entry.Text = clampText(m.Text, projectionSummaryBytes)
		default:
			entry.Text = clampText(m.Text, projectionTextBytes)
		}
		if entry.Text != m.Text && m.Meta.Kind != sessions.BlockPlan && m.Meta.Kind != sessions.BlockQuestion {
			meta.BodyOmitted = true
		}
		out = append(out, fitStructuredProjection(entry))
	}
	return out
}

// compactMeta copies the metadata into the projection's bounded form.
func compactMeta(meta *sessions.StructuredMeta) *sessions.StructuredMeta {
	copied := &sessions.StructuredMeta{
		Kind:        sessions.BlockKind(clampText(string(meta.Kind), 32)),
		CallID:      clampText(meta.CallID, 128),
		ToolName:    clampText(meta.ToolName, 64),
		Summary:     clampText(meta.Summary, projectionSummaryBytes),
		IsError:     meta.IsError,
		BodyOmitted: meta.BodyOmitted,
	}
	for _, file := range meta.Files {
		if len(copied.Files) >= 8 {
			break
		}
		copied.Files = append(copied.Files, sessions.DiffFileSummary{
			Path:      clampText(file.Path, projectionSummaryBytes),
			Additions: file.Additions,
			Deletions: file.Deletions,
			Preview:   clampLines(file.Preview, projectionPreviewLines),
		})
	}
	for _, step := range meta.Plan {
		if len(copied.Plan) >= 40 {
			break
		}
		copied.Plan = append(copied.Plan, sessions.PlanStep{
			Step: clampText(step.Step, projectionSummaryBytes), Status: clampText(step.Status, 32),
		})
	}
	for _, question := range meta.Questions {
		if len(copied.Questions) >= 8 {
			break
		}
		item := sessions.QuestionItem{
			Header: clampText(question.Header, projectionSummaryBytes),
			Prompt: clampText(question.Prompt, projectionSummaryBytes),
		}
		for _, option := range question.Options {
			if len(item.Options) >= 8 {
				break
			}
			item.Options = append(item.Options, clampText(option, projectionSummaryBytes))
		}
		copied.Questions = append(copied.Questions, item)
	}
	before, _ := json.Marshal(meta)
	after, _ := json.Marshal(copied)
	if string(before) != string(after) {
		copied.BodyOmitted = true
	}
	return copied
}

// fitStructuredProjection enforces a wire-size limit, including JSON escaping
// and every metadata field. It preserves one output entry per input block; the
// envelope planner can omit an oversized record explicitly, never silently lose
// parallel calls while advancing the raw-record cursor.
func fitStructuredProjection(entry sessions.SyncedMessage) sessions.SyncedMessage {
	if entry.Meta == nil {
		return entry
	}
	entry.Role = clampText(entry.Role, 32)
	entry.Kind = clampText(entry.Kind, 32)
	entry.Timestamp = clampText(entry.Timestamp, 64)
	meta := compactMeta(entry.Meta)
	entry.Meta = meta
	for {
		raw, _ := json.Marshal(entry)
		if len(raw) <= maxStructuredProjectionBytes {
			return entry
		}
		meta.BodyOmitted = true
		if len(entry.Text) > 128 {
			entry.Text = clampText(entry.Text, len(entry.Text)/2)
			continue
		}
		// Shrink previews first, retaining the path and change counts.
		shrunk := false
		for i := range meta.Files {
			if len(meta.Files[i].Preview) > 64 {
				meta.Files[i].Preview = clampText(meta.Files[i].Preview, len(meta.Files[i].Preview)/2)
				shrunk = true
			}
		}
		if shrunk {
			continue
		}
		switch {
		case len(meta.Files) > 1:
			meta.Files = meta.Files[:len(meta.Files)-1]
		case len(meta.Plan) > 1:
			meta.Plan = meta.Plan[:len(meta.Plan)-1]
		case len(meta.Questions) > 0:
			last := len(meta.Questions) - 1
			if len(meta.Questions[last].Options) > 0 {
				meta.Questions[last].Options = meta.Questions[last].Options[:len(meta.Questions[last].Options)-1]
			} else if last > 0 {
				meta.Questions = meta.Questions[:last]
			} else {
				meta.Questions = nil
			}
		case entry.Text != "":
			entry.Text = ""
		case len(meta.Files) > 0:
			meta.Files = nil
		case len(meta.Plan) > 0:
			meta.Plan = nil
		default:
			// Normalize presentation-only scalars too: JSON can expand each
			// control byte sixfold. Keep the bounded correlation ID intact.
			meta.Summary = ""
			entry.Role, entry.Kind, entry.Timestamp = "tool", "block", ""
		}
	}
}

// clampResult keeps a head and a tail of a tool result so a card can show what
// happened without carrying the body.
func clampResult(text string) (string, bool) {
	if len(text) <= projectionResultBytes {
		return text, false
	}
	half := projectionResultBytes / 2
	head := clampText(text, half)
	start := len(text) - half
	for start < len(text) && text[start]&0xC0 == 0x80 {
		start++
	}
	return head + text[start:], true
}

func clampText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && text[cut]&0xC0 == 0x80 {
		cut--
	}
	return text[:cut] + "…"
}

func clampLines(text string, limit int) string {
	lines := strings.Split(text, "\n")
	if len(lines) > limit {
		lines = lines[:limit]
	}
	for i := range lines {
		lines[i] = clampText(lines[i], 160)
	}
	return strings.Join(lines, "\n")
}

// projectable keeps the conversational text an operator needs to read and
// search: user and assistant messages. Tool output, tool arguments and status
// records never enter the projection unless the adapter supplied structured
// metadata for them.
func projectable(in []sessions.Message) []sessions.SyncedMessage {
	return compactForProjection(in)
}
