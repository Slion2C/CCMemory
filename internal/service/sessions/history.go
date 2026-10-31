package sessions

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"agentrepo/internal/repository/native"
)

// historyWindow bounds how many bytes one history page reads. A page may also
// contain fewer records when a single native record is larger than the window;
// such a record is skipped with a warning so paging always progresses.
const historyWindow int64 = 2 << 20 // 2 MiB

// ErrStaleCursor reports a byte cursor that no longer points inside the native
// transcript, for example because the file was rewritten or shrank. The web
// layer maps it to 409 so the UI can fall back to the newest page.
var ErrStaleCursor = errors.New("历史游标已失效，请重新打开会话")

// History is one page of a native conversation, decoded for the web API.
//
// Before is the byte cursor of the first record in this page: requesting the
// next page with it returns strictly older records. HasMore reports whether an
// older page exists. Warnings describe records that could not be shown without
// discarding the rest of the page.
type History struct {
	Messages []native.Message `json:"messages"`
	Before   int64            `json:"before"`
	HasMore  bool             `json:"hasMore"`
	Warnings []string         `json:"warnings"`
	// WarningDetails is the machine-readable companion of Warnings, using the
	// same taxonomy as the catalog scan. It is additive so existing clients
	// that only read warnings keep working.
	WarningDetails []native.WarningDetail `json:"warningDetails"`
}

// ReadHistory returns one page of the transcript, newest page first.
//
// before = 0 returns the newest page. Otherwise it must be a cursor from a
// previous History.Before and returns the records immediately older than that
// cursor. The native file is only ever opened for reading.
//
// Paging guarantees: consecutive pages never overlap and never skip a readable
// record, a torn final line (an in-progress native write) is ignored without an
// error, and a single record larger than the window is skipped with a warning
// while the cursor still moves strictly backwards.
func ReadHistory(session Session, before int64) (History, error) {
	history := History{
		Messages:       []native.Message{},
		Warnings:       []string{},
		WarningDetails: []native.WarningDetail{},
	}
	adapter, ok := native.For(session.Agent)
	if !ok {
		return history, fmt.Errorf("不支持的 Agent %q", session.Agent)
	}

	file, err := os.Open(session.File)
	if err != nil {
		return history, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return history, err
	}
	if !info.Mode().IsRegular() {
		return history, fmt.Errorf("会话文件类型已变化")
	}
	size := info.Size()
	if before < 0 {
		before = 0
	}
	if before > size {
		return history, ErrStaleCursor
	}
	end := size
	if before > 0 {
		end = before
	}
	if end == 0 {
		return history, nil
	}

	start := end - historyWindow
	if start < 0 {
		start = 0
	}

	// Read one byte before the window to learn whether the window starts on a
	// record boundary. Paging backwards from an arbitrary byte offset would
	// otherwise drop records at one boundary and repeat them at the next.
	readOffset := start
	if start > 0 {
		readOffset--
	}
	buffer := make([]byte, end-readOffset)
	n, err := file.ReadAt(buffer, readOffset)
	if err != nil && !errors.Is(err, io.EOF) {
		return history, err
	}
	buffer = buffer[:n]
	aligned := readOffset == start
	if !aligned {
		if len(buffer) == 0 {
			return history, ErrStaleCursor
		}
		aligned = buffer[0] == '\n'
		buffer = buffer[1:]
	}
	if int64(len(buffer)) != end-start {
		// The file changed between stat and read; ask the client to reset.
		return history, ErrStaleCursor
	}

	firstNewline := bytes.IndexByte(buffer, '\n')
	if firstNewline < 0 {
		// The window lies entirely inside an unfinished final record that is
		// larger than a page. It is an in-progress write, not an error: skip
		// it and let the caller read the records before it.
		recordStart := start
		if !aligned {
			recordStart, err = lineStartBefore(file, start)
			if err != nil {
				return history, err
			}
		}
		history.Before = recordStart
		history.HasMore = recordStart > 0
		return history, nil
	}

	if aligned {
		// Every newline-terminated line in the window is a complete record.
		// A final line without a newline is an in-progress write and is
		// ignored by decodeHistoryLines.
		history.Before = start
		history.HasMore = start > 0
		decodeHistoryLines(adapter, buffer, &history)
		return history, nil
	}

	if firstNewline+1 == len(buffer) {
		// The window starts inside a record and only its tail is visible:
		// that record is larger than a page and cannot be decoded in full.
		// Skip it and point the cursor at its start so no other record is
		// ever duplicated or lost.
		recordStart, err := lineStartBefore(file, start)
		if err != nil {
			return history, err
		}
		history.appendWarnings(native.NewOversizedWarning("2 MiB"))
		history.Before = recordStart
		history.HasMore = recordStart > 0
		return history, nil
	}

	// Drop the torn head of the record that crosses the window start.
	pageStart := start + int64(firstNewline) + 1
	history.Before = pageStart
	history.HasMore = pageStart < end
	decodeHistoryLines(adapter, buffer[firstNewline+1:], &history)
	return history, nil
}

// appendWarnings records a single already-classified warning.
func (h *History) appendWarnings(warnings ...native.Warning) {
	for _, warning := range warnings {
		h.Warnings = append(h.Warnings, warning.Detail)
		h.WarningDetails = append(h.WarningDetails,
			native.WarningDetail{Kind: string(warning.Kind), Message: warning.Detail})
	}
}

// decodeHistoryLines decodes the newline-terminated records in data. A final
// line without a newline belongs to a writer that has not finished the record,
// so it is left out instead of being reported as corrupt. Non-fatal record
// problems go through the same aggregator the catalog uses, so one broken file
// yields one summary per kind instead of one warning per line.
func decodeHistoryLines(adapter native.Adapter, data []byte, history *History) {
	agg := native.NewAggregator()
	ordinal := 0

	for len(data) > 0 {
		newline := bytes.IndexByte(data, '\n')
		if newline < 0 {
			break
		}
		line := data[:newline]
		data = data[newline+1:]
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		ordinal++
		messages, warnings := adapter.Decode(line)
		history.Messages = append(history.Messages, messages...)
		for _, warning := range warnings {
			agg.Add(warning, ordinal)
		}
	}

	history.appendWarnings(agg.Summaries(func(record int) string {
		return fmt.Sprintf("本页第 %d 条记录", record)
	})...)
}

// lineStartBefore returns the byte offset of the start of the record that
// contains pos. It scans backwards in bounded chunks and returns 0 when the
// record starts at the beginning of the file.
func lineStartBefore(file *os.File, pos int64) (int64, error) {
	const chunk = 64 << 10
	for end := pos; end > 0; {
		start := end - chunk
		if start < 0 {
			start = 0
		}
		buffer := make([]byte, end-start)
		n, err := file.ReadAt(buffer, start)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if index := bytes.LastIndexByte(buffer[:n], '\n'); index >= 0 {
			return start + int64(index) + 1, nil
		}
		end = start
	}
	return 0, nil
}
