package lineage

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/redact"
)

const RecordFormat = "agentrepo-display-v1"

// Record omits native offsets and cwd metadata. A restore may rewrite cwd and
// native byte offsets without changing this redacted platform history chain.
type Record struct {
	Messages []sessions.Message `json:"messages"`
}

type Transcript struct {
	Lines []string
	Heads []Head
	Cut   NativeCut
	// Base is the protocol head at which Heads[0] sits. A zero Base is a transcript that
	// starts at the beginning of the native file. A non-zero Base is an incremental
	// transcript: Heads[0] is the head after Base.Records records, and Lines[i] is record
	// Base.Records+i.
	Base     Head
	Complete bool
}

func ReadTranscript(ctx context.Context, src io.Reader, adapter sessions.TranscriptAdapter) (Transcript, error) {
	return ExtendTranscript(ctx, src, adapter, Transcript{Heads: []Head{EmptyHead()}, Cut: NativeCut{Hash: EmptyHead().Hash, AdapterVersion: RecordFormat}, Complete: true})
}

// ExtendTranscript continues a previously validated prefix from its native cut.
// Callers must verify that src begins immediately after the unchanged prefix.
func ExtendTranscript(ctx context.Context, src io.Reader, adapter sessions.TranscriptAdapter, out Transcript) (Transcript, error) {
	out.Complete = true
	reader := newRecordReader(src, adapter)
	for {
		rec, ok, err := reader.next(ctx)
		if err != nil {
			return out, err
		}
		if !ok {
			out.Complete = reader.clean
			return out, nil
		}
		head, err := Advance(out.Heads[len(out.Heads)-1], []string{rec.line})
		if err != nil {
			return out, err
		}
		out.Lines = append(out.Lines, rec.line)
		out.Heads = append(out.Heads, head)
		out.Cut = extendCut(out.Cut, rec.raw)
	}
}

// ReadTranscriptTail parses src from record 0 but keeps only the Lines and Heads
// after hub.Records. The Hub head is a fence: once hub.Records records are read the
// chain head must equal hub (Offset, Records and Hash), otherwise the local file
// forked from the Hub and the result is ErrConflict. A source with fewer records
// than hub.Records means the Hub is ahead of this copy, which is a conflict too.
//
// The result is incremental: Base is hub, Heads[0] is hub, and Lines[i] is record
// hub.Records+i, which is the layout FlushCanonical already expects. Cut covers the
// whole parsed source, like ReadTranscript. With hub == EmptyHead() the result is
// identical to ReadTranscript (Base stays the zero value). Memory is
// O(records after hub); the skipped prefix is hashed and dropped record by record.
// Any error returns the zero Transcript, so a partial result cannot be used.
func ReadTranscriptTail(ctx context.Context, src io.Reader, adapter sessions.TranscriptAdapter, hub Head) (Transcript, error) {
	if !hub.Valid() {
		return Transcript{}, ErrConflict
	}
	empty := EmptyHead()
	head, cut := empty, NativeCut{Hash: empty.Hash, AdapterVersion: RecordFormat}
	out := Transcript{}
	if hub == empty {
		// Nothing to skip: this is the full transcript, Base stays zero.
		out.Heads = []Head{empty}
	}
	reader := newRecordReader(src, adapter)
	for {
		rec, ok, err := reader.next(ctx)
		if err != nil {
			return Transcript{}, err
		}
		if !ok {
			break
		}
		head, err = Advance(head, []string{rec.line})
		if err != nil {
			return Transcript{}, err
		}
		cut = extendCut(cut, rec.raw)
		switch {
		case head.Records < hub.Records:
			// Prefix already known to the Hub: hashed above, not retained.
		case head.Records == hub.Records:
			if head != hub {
				return Transcript{}, ErrConflict
			}
			out.Base, out.Heads = hub, []Head{hub}
		default:
			out.Lines = append(out.Lines, rec.line)
			out.Heads = append(out.Heads, head)
		}
	}
	if head.Records < hub.Records {
		return Transcript{}, ErrConflict
	}
	out.Cut, out.Complete = cut, reader.clean
	return out, nil
}

// TranscriptStats is the end state of a full parse without the per-record data.
type TranscriptStats struct {
	Cut      NativeCut
	Head     Head
	Complete bool
}

// ReadTranscriptStats parses src exactly like ReadTranscript but keeps neither
// Lines nor the intermediate Heads, so memory stays constant for any file size. Any
// error returns the zero TranscriptStats.
func ReadTranscriptStats(ctx context.Context, src io.Reader, adapter sessions.TranscriptAdapter) (TranscriptStats, error) {
	empty := EmptyHead()
	head, cut := empty, NativeCut{Hash: empty.Hash, AdapterVersion: RecordFormat}
	reader := newRecordReader(src, adapter)
	for {
		rec, ok, err := reader.next(ctx)
		if err != nil {
			return TranscriptStats{}, err
		}
		if !ok {
			return TranscriptStats{Cut: cut, Head: head, Complete: reader.clean}, nil
		}
		head, err = Advance(head, []string{rec.line})
		if err != nil {
			return TranscriptStats{}, err
		}
		cut = extendCut(cut, rec.raw)
	}
}

// nativeRecord is one complete native line and the redacted platform line made from it.
type nativeRecord struct {
	raw  []byte // native bytes including the newline; they feed NativeCut
	line string // redacted platform record including the newline; it feeds Head
}

// recordReader splits a native JSONL source and converts each line. The full,
// tail and stats readers share it so they apply identical validation, redaction
// and limits; a divergence would break the hash chains the Hub compares.
type recordReader struct {
	r       *bufio.Reader
	adapter sessions.TranscriptAdapter
	// clean is set at EOF: true when the source ended on a record boundary, false
	// when an unterminated last line was left unread.
	clean bool
}

func newRecordReader(src io.Reader, adapter sessions.TranscriptAdapter) *recordReader {
	return &recordReader{r: bufio.NewReaderSize(src, 64<<10), adapter: adapter}
}

// next returns the next complete record. ok is false at EOF, after which clean
// tells whether a partial last line remains. The context is checked between
// buffered fragments as well as records.
func (rr *recordReader) next(ctx context.Context) (nativeRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return nativeRecord{}, false, err
	}
	var raw []byte
	for {
		if err := ctx.Err(); err != nil {
			return nativeRecord{}, false, err
		}
		part, err := rr.r.ReadSlice('\n')
		needed := len(raw) + len(part)
		if needed > 4<<20 {
			return nativeRecord{}, false, fmt.Errorf("native record exceeds 4 MiB")
		}
		if needed > cap(raw) {
			// Explicit geometric growth avoids repeatedly copying large
			// metadata records with the smaller general slice growth factor.
			capacity := min(4<<20, max(needed, cap(raw)*2))
			next := make([]byte, len(raw), capacity)
			copy(next, raw)
			raw = next
		}
		raw = append(raw, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			rr.clean = len(raw) == 0
			return nativeRecord{}, false, nil
		}
		if err != nil {
			return nativeRecord{}, false, err
		}
		break
	}
	if !json.Valid(raw) {
		return nativeRecord{}, false, fmt.Errorf("native record is not valid JSON")
	}
	messages, _ := rr.adapter.Decode(raw)
	if messages == nil {
		messages = []sessions.Message{}
	}
	// Redact every displayable field, not only Text: Meta carries shell commands,
	// diff previews, plans and questions that may quote credentials.
	for i := range messages {
		messages[i] = redact.Message(messages[i])
	}
	data, err := json.Marshal(Record{Messages: messages})
	if err != nil {
		return nativeRecord{}, false, err
	}
	if len(data) > 512<<10 {
		return nativeRecord{}, false, fmt.Errorf("redacted record exceeds upload limit")
	}
	return nativeRecord{raw: raw, line: string(data) + "\n"}, true, nil
}

// extendCut chains one native record into the cut: Offset and Records move on and
// the hash covers the previous hash, the record length and its bytes.
func extendCut(cut NativeCut, raw []byte) NativeCut {
	prev, _ := hex.DecodeString(cut.Hash)
	h := sha256.New()
	h.Write([]byte("agentrepo-native-record-v1\x00"))
	h.Write(prev)
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(raw)))
	h.Write(size[:])
	h.Write(raw)
	cut.Hash = hex.EncodeToString(h.Sum(nil))
	cut.Offset += int64(len(raw))
	cut.Records++
	return cut
}
