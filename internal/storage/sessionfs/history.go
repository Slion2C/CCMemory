package sessionfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	sessions "agentrepo/internal/sessions"
)

// historyWindow bounds how many bytes one history page reads. A page may also
// contain fewer records when a single native record is larger than the window;
// such a record is skipped with a warning so paging always progresses.
const historyWindow int64 = 2 << 20

// sessions.ErrStaleCursor reports a byte cursor that no longer points inside the native
// transcript. The web layer maps it to 409 so the UI can fall back to the
// newest page. The canonical value lives in model so callers can match it
// without importing this implementation package.

// ReadHistory returns one page of the transcript, newest page first.
//
// before = 0 returns the newest page. Otherwise it must be a cursor from a
// previous page's Before cursor and returns the records immediately older than
// that cursor. The native file is only ever opened for reading.
//
// Paging guarantees: consecutive pages never overlap and never skip a readable
// record, a torn final line (an in-progress native write) is ignored without an
// error, and a single record larger than the window is skipped with a warning
// while the cursor still moves strictly backwards.
func ReadHistory(session sessions.Session, before int64, adapters ...sessions.TranscriptAdapter) (sessions.History, error) {
	history := sessions.History{
		Messages:       []sessions.Message{},
		Warnings:       []string{},
		WarningDetails: []sessions.WarningDetail{},
	}
	var adapter sessions.TranscriptAdapter
	for _, a := range adapters {
		if a.Name() == session.Agent {
			adapter = a
			break
		}
	}
	ok := adapter != nil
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
		return history, sessions.ErrStaleCursor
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
			return history, sessions.ErrStaleCursor
		}
		aligned = buffer[0] == '\n'
		buffer = buffer[1:]
	}
	if int64(len(buffer)) != end-start {
		// The file changed between stat and read; ask the client to reset.
		return history, sessions.ErrStaleCursor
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
		appendWarnings(&history, sessions.NewOversizedWarning("2 MiB"))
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

// appendWarnings records a batch of already-classified warnings on one page.
func appendWarnings(h *sessions.History, warnings ...sessions.Warning) {
	for _, warning := range warnings {
		h.Warnings = append(h.Warnings, warning.Detail)
		h.WarningDetails = append(h.WarningDetails,
			sessions.WarningDetail{Kind: string(warning.Kind), Message: warning.Detail})
	}
}

// decodeHistoryLines decodes the newline-terminated records in data. A final
// line without a newline belongs to a writer that has not finished the record,
// so it is left out instead of being reported as corrupt. Non-fatal record
// problems go through the same aggregator the catalog uses, so one broken file
// yields one summary per kind instead of one warning per line.
func decodeHistoryLines(adapter sessions.TranscriptAdapter, data []byte, history *sessions.History) {
	agg := sessions.NewAggregator()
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

	appendWarnings(history, agg.Summaries(func(record int) string {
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
