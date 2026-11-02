package local

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/native"
	"agentrepo/internal/repository/redact"
)

const (
	maxHistoryBatchBytes = 512 << 10
	maxHistoryLineBytes  = 2 << 20
	headHashBytes        = 512
	maxHistoryBatchLines = 200
)

// IncrementalLine is one complete JSONL line, with half-open byte offsets.
type IncrementalLine struct {
	Offset    int64
	EndOffset int64
	Data      []byte
}

// IncrementalRead is the result of a read-only tail operation. NextOffset is
// advanced only through a terminating newline; a torn final line is retained
// for the next call.
type IncrementalRead struct {
	Lines        []IncrementalLine
	NextOffset   int64
	FileHeadHash string
	Reset        bool
	Warnings     []model.WarningDetail
}

// ReadIncrementalLines reads at most one batch from path starting at offset.
// It uses os.Open only, never truncates or updates the source, and treats an
// unterminated final line as in-progress input. A changed head or truncation
// resets the cursor to zero.
func ReadIncrementalLines(path string, offset int64) (IncrementalRead, error) {
	file, err := os.Open(path)
	if err != nil {
		return IncrementalRead{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return IncrementalRead{}, err
	}
	if !info.Mode().IsRegular() {
		return IncrementalRead{}, fmt.Errorf("会话文件类型已变化")
	}
	head, err := readHeadHash(file, info.Size())
	if err != nil {
		return IncrementalRead{}, err
	}
	if offset < 0 {
		offset = 0
	}
	if offset > info.Size() {
		offset = 0
		return IncrementalRead{NextOffset: 0, FileHeadHash: head, Reset: true}, nil
	}
	if offset == info.Size() {
		return IncrementalRead{NextOffset: offset, FileHeadHash: head}, nil
	}
	result := IncrementalRead{NextOffset: offset, FileHeadHash: head}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return IncrementalRead{}, err
	}
	reader := bufio.NewReaderSize(file, 64<<10)
	position := offset
	lines := 0
	for lines < maxHistoryBatchLines {
		lineStart := position
		var line []byte
		over := false
		complete := false
		for {
			part, readErr := reader.ReadSlice('\n')
			position += int64(len(part))
			if len(line)+len(part) > maxHistoryLineBytes {
				over = true
			} else if !over {
				line = append(line, part...)
			}
			if readErr == bufio.ErrBufferFull {
				continue
			}
			if errors.Is(readErr, io.EOF) { // half line: leave the cursor unchanged
				return result, nil
			}
			if readErr != nil {
				return IncrementalRead{}, readErr
			}
			complete = true
			break
		}
		if !complete {
			break
		}
		lineEnd := position
		result.NextOffset = lineEnd
		if len(line) > 0 && line[len(line)-1] == '\n' {
			line = line[:len(line)-1]
		}
		if over {
			lines++
			result.Warnings = append(result.Warnings, model.WarningDetail{Kind: string(native.Oversized), Message: "单条历史记录超过 2 MiB，正文已省略"})
			result.Lines = append(result.Lines, IncrementalLine{Offset: lineStart, EndOffset: lineEnd, Data: []byte(`{"oversized":true}`)})
			continue
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		lines++
		if len(result.Lines) > 0 && totalLineBytes(result.Lines)+len(line) > maxHistoryBatchBytes {
			// The cursor has already consumed the line. Return it as the next
			// batch boundary by restoring the offset; the next call rereads it.
			result.NextOffset = lineStart
			break
		}
		result.Lines = append(result.Lines, IncrementalLine{Offset: lineStart, EndOffset: lineEnd, Data: line})
	}
	return result, nil
}

func totalLineBytes(lines []IncrementalLine) int {
	n := 0
	for _, line := range lines {
		n += len(line.Data)
	}
	return n
}

func readHeadHash(file *os.File, size int64) (string, error) {
	n := size
	if n > headHashBytes {
		n = headHashBytes
	}
	buf := make([]byte, n)
	if n > 0 {
		read, err := file.ReadAt(buf, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		buf = buf[:read]
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]), nil
}

// DecodeIncremental converts complete lines into upload messages and applies
// redaction to the decoded in-memory copies. Native files are never reopened
// for writing by this helper.
func DecodeIncremental(adapter native.Adapter, lines []IncrementalLine) ([]model.SyncedMessage, []model.WarningDetail) {
	var out []model.SyncedMessage
	var warnings []model.WarningDetail
	for _, line := range lines {
		if bytes.Equal(line.Data, []byte(`{"oversized":true}`)) {
			out = append(out, model.SyncedMessage{LineOffset: line.Offset, LineEndOffset: line.EndOffset, MsgIndex: 0, Role: "tool", Kind: "oversized", Text: "[超大记录已省略]"})
			warnings = append(warnings, model.WarningDetail{Kind: string(native.Oversized), Message: "单条历史记录超过 2 MiB，正文已省略"})
			continue
		}
		messages, ws := adapter.Decode(line.Data)
		for _, warning := range ws {
			warnings = append(warnings, model.WarningDetail{Kind: string(warning.Kind), Message: warning.Detail})
		}
		for i, message := range redact.Messages(messages) {
			out = append(out, model.SyncedMessage{LineOffset: line.Offset, LineEndOffset: line.EndOffset, MsgIndex: i, Role: message.Role, Kind: "message", Text: message.Text, Timestamp: message.Time})
		}
	}
	return out, warnings
}
