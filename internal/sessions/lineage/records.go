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
	r := bufio.NewReaderSize(src, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		var raw []byte
		for {
			part, err := r.ReadSlice('\n')
			raw = append(raw, part...)
			if len(raw) > 4<<20 {
				return out, fmt.Errorf("native record exceeds 4 MiB")
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			if err == io.EOF {
				out.Complete = len(raw) == 0
				return out, nil
			}
			if err != nil {
				return out, err
			}
			break
		}
		if !json.Valid(raw) {
			return out, fmt.Errorf("native record is not valid JSON")
		}
		messages, _ := adapter.Decode(raw)
		if messages == nil {
			messages = []sessions.Message{}
		}
		for i := range messages {
			messages[i].Text = redact.Text(messages[i].Text)
		}
		data, err := json.Marshal(Record{Messages: messages})
		if err != nil {
			return out, err
		}
		if len(data) > 512<<10 {
			return out, fmt.Errorf("redacted record exceeds upload limit")
		}
		line := string(data) + "\n"
		head, err := Advance(out.Heads[len(out.Heads)-1], []string{line})
		if err != nil {
			return out, err
		}
		out.Lines = append(out.Lines, line)
		out.Heads = append(out.Heads, head)
		prev, _ := hex.DecodeString(out.Cut.Hash)
		h := sha256.New()
		h.Write([]byte("agentrepo-native-record-v1\x00"))
		h.Write(prev)
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(raw)))
		h.Write(size[:])
		h.Write(raw)
		out.Cut.Hash = hex.EncodeToString(h.Sum(nil))
		out.Cut.Offset += int64(len(raw))
		out.Cut.Records++
	}
}
