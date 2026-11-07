package lineage

import (
	"context"
	"errors"
	"io"

	"agentrepo/internal/sessions"
)

// ErrInvalidWindowLimit rejects a zero or negative record or byte limit.
var ErrInvalidWindowLimit = errors.New("transcript window limit must be positive")

// TranscriptAnchor is a resume point: the native cut and the protocol head of the
// same validated prefix. Cut.Records must equal Head.Records.
type TranscriptAnchor struct {
	Cut  NativeCut
	Head Head
}

// EmptyAnchor is the anchor before the first record of a native file.
func EmptyAnchor() TranscriptAnchor {
	empty := EmptyHead()
	return TranscriptAnchor{Cut: NativeCut{Hash: empty.Hash, AdapterVersion: RecordFormat}, Head: empty}
}

func (a TranscriptAnchor) valid() bool {
	c := a.Cut
	if !a.Head.Valid() || c.Offset < 0 || c.Records < 0 || !ValidHash(c.Hash) || !validID(c.AdapterVersion) || c.Records != a.Head.Records {
		return false
	}
	return c.Records != 0 || (c.Offset == 0 && c.Hash == EmptyHead().Hash)
}

// ReadTranscriptWindow reads a bounded window of records that follows anchor.
//
// src must start exactly at anchor.Cut.Offset. The caller must prove that the native
// bytes before that offset are unchanged. The window checks only the anchor's own
// fields. It retains at most maxRecords records and at most maxBytes of canonical
// (redacted) bytes. The first record is always retained, even when it alone exceeds
// maxBytes. It is never truncated or omitted.
//
// Base and Heads[0] are anchor.Head. Cut is the native cut after the last retained
// record. A caller continues from that Cut by reopening src at Cut.Offset.
//
// When a limit stops the read, more is true. The next complete record was read and
// validated only to learn that it does not fit. It is discarded, so the caller must
// reseek instead of reading on from the same src.
//
// Complete is false only when the source ends in an unterminated last line. That line
// is never consumed. A window that stops at a limit reports Complete true, which means
// its retained records are complete lines. It does not mean the native source is
// complete. A caller that gates a final checkpoint on source completeness must check
// the final bytes and stability separately.
//
// Validation, redaction, and cancellation (checked per record) are shared with
// ReadTranscript. Any error returns the zero Transcript and false.
func ReadTranscriptWindow(ctx context.Context, src io.Reader, adapter sessions.TranscriptAdapter, anchor TranscriptAnchor, maxRecords int, maxBytes int64) (Transcript, bool, error) {
	if maxRecords <= 0 || maxBytes <= 0 {
		return Transcript{}, false, ErrInvalidWindowLimit
	}
	if !anchor.valid() {
		return Transcript{}, false, ErrConflict
	}
	out := Transcript{Base: anchor.Head, Heads: []Head{anchor.Head}, Cut: anchor.Cut}
	head, cut := anchor.Head, anchor.Cut
	var retained int64
	reader := newRecordReader(src, adapter)
	for {
		rec, ok, err := reader.next(ctx)
		if err != nil {
			return Transcript{}, false, err
		}
		if !ok {
			out.Complete = reader.clean
			return out, false, nil
		}
		size := int64(len(rec.line))
		if len(out.Lines) > 0 && (len(out.Lines) >= maxRecords || retained+size > maxBytes) {
			// The lookahead record is discarded. out.Cut and out.Heads still end at the last retained record.
			out.Complete = true
			return out, true, nil
		}
		head, err = Advance(head, []string{rec.line})
		if err != nil {
			return Transcript{}, false, err
		}
		cut = extendCut(cut, rec.raw)
		retained += size
		out.Lines = append(out.Lines, rec.line)
		out.Heads = append(out.Heads, head)
		out.Cut = cut
	}
}
