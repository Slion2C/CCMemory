package livesync

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"

	"agentrepo/internal/sessions"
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

// projectable keeps the conversational text an operator needs to read and
// search: user and assistant messages. Tool output, tool arguments and status
// records never enter the projection.
func projectable(in []sessions.Message) []sessions.SyncedMessage {
	var out []sessions.SyncedMessage
	for _, m := range in {
		if (m.Role == "user" || m.Role == "assistant") && m.Text != "" {
			out = append(out, sessions.SyncedMessage{Role: m.Role, Kind: "text", Text: m.Text, Timestamp: m.Time})
		}
	}
	return out
}
