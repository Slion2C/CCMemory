package sessionfs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	sessions "agentrepo/internal/sessions"
)

const (
	// defaultStreamTail is the first window a client receives. Older records
	// stay reachable through the byte-cursor history endpoint.
	defaultStreamTail int64 = 256 << 10
	maxStreamTail     int64 = 1 << 20
	// activePoll and idlePoll trade latency for file stats. A transcript that
	// changed recently is inside an Agent turn; one that has not moved for a
	// while is idle, and polling it twice a second would be waste.
	activePoll = 400 * time.Millisecond
	idlePoll   = 2 * time.Second
	// activeWindow is how long after the last write a stream stays on the fast
	// poll interval.
	activeWindow = 30 * time.Second
	// streamWait bounds one Next call so the handler can send a keepalive.
	streamWait = 3 * time.Second
	// turnTailBytes is how much of the file the turn-state fallback inspects.
	turnTailBytes = 64 << 10
	// defaultMaterializeInterval bounds how often live streams refresh a
	// derived transcript from its native store.
	defaultMaterializeInterval = 2 * time.Second
	streamMaterializeTimeout   = 10 * time.Second
)

// Streamer opens live transcript streams. It is a capability the composition
// root wires from the same adapter list the catalog uses.
type Streamer struct {
	Adapters            []sessions.TranscriptAdapter
	DerivedDir          string
	MaterializeInterval time.Duration
}

// OpenStream starts one live view. The native file is only ever opened for
// reading; the terminal stays the single writer of the transcript.
func (s Streamer) OpenStream(session sessions.Session, tailBytes int64) (sessions.SessionStream, error) {
	var adapter sessions.TranscriptAdapter
	for _, candidate := range s.Adapters {
		if candidate.Name() == session.Agent {
			adapter = candidate
			break
		}
	}
	if adapter == nil {
		return nil, fmt.Errorf("不支持的 Agent %q", session.Agent)
	}
	if session.File == "" {
		return nil, fmt.Errorf("会话缺少原生文件路径")
	}
	if tailBytes <= 0 {
		tailBytes = defaultStreamTail
	}
	if tailBytes > maxStreamTail {
		tailBytes = maxStreamTail
	}
	interval := s.MaterializeInterval
	if interval <= 0 {
		interval = defaultMaterializeInterval
	}
	return &streamSource{
		path:                session.File,
		home:                session.Home,
		sessionID:           session.ID,
		derivedDir:          s.DerivedDir,
		materializeInterval: interval,
		adapter:             adapter,
		tail:                tailBytes,
		offset:              -1,
		lastChange:          time.Now(),
		openFile:            os.Open,
	}, nil
}

// TurnState derives the coarse activity of one session's newest turn without
// opening a stream. It is the fallback the API uses when no hook reported an
// activity, and it never guesses beyond what the records prove.
func (s Streamer) TurnState(session sessions.Session) (sessions.TurnState, error) {
	var adapter sessions.TranscriptAdapter
	for _, candidate := range s.Adapters {
		if candidate.Name() == session.Agent {
			adapter = candidate
			break
		}
	}
	if adapter == nil {
		return "", fmt.Errorf("不支持的 Agent %q", session.Agent)
	}
	inspector, ok := adapter.(interface {
		DeriveTurnState([]byte) sessions.TurnState
	})
	if !ok || session.File == "" {
		return "", nil
	}
	return tailTurnState(session.File, inspector), nil
}

// tailTurnState reads the bounded tail and asks the adapter to classify it.
func tailTurnState(path string, inspector interface {
	DeriveTurnState([]byte) sessions.TurnState
}) sessions.TurnState {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	return tailTurnStateFrom(file, inspector)
}

// tailTurnStateFrom classifies the bounded tail of an already-open transcript,
// so a stream frame never needs a second handle just to read the tail.
func tailTurnStateFrom(file *os.File, inspector interface {
	DeriveTurnState([]byte) sessions.TurnState
}) sessions.TurnState {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	start := info.Size() - turnTailBytes
	if start < 0 {
		start = 0
	}
	buffer := make([]byte, info.Size()-start)
	n, err := file.ReadAt(buffer, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	return inspector.DeriveTurnState(buffer[:n])
}

type streamSource struct {
	path                string
	home                string
	sessionID           string
	derivedDir          string
	materializeInterval time.Duration
	lastMaterialize     time.Time
	adapter             sessions.TranscriptAdapter
	tail                int64
	offset              int64
	headHash            string
	headLen             int64
	anchorHash          string
	anchorEnd           int64
	observed            os.FileInfo
	started             bool
	lastChange          time.Time
	closed              bool
	// openFile is the read-only opener for the transcript. It is os.Open in
	// production; tests replace it to count the handles one poll needs.
	openFile func(string) (*os.File, error)
}

func (s *streamSource) Close() error {
	s.closed = true
	return nil
}

func (s *streamSource) Next(ctx context.Context) (sessions.StreamFrame, bool, error) {
	if s.closed {
		return sessions.StreamFrame{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return sessions.StreamFrame{}, false, err
	}
	if !s.started {
		s.started = true
		frame, err := s.open("backlog")
		if err != nil {
			return sessions.StreamFrame{}, false, err
		}
		s.lastChange = time.Now()
		return frame, true, nil
	}
	deadline := time.Now().Add(streamWait)
	for {
		frame, ok, err := s.poll(ctx)
		if err != nil || ok {
			return frame, ok, err
		}
		if !time.Now().Before(deadline) {
			return sessions.StreamFrame{}, false, nil
		}
		wait := s.interval()
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		select {
		case <-ctx.Done():
			return sessions.StreamFrame{}, false, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (s *streamSource) interval() time.Duration {
	if time.Since(s.lastChange) < activeWindow {
		return activePoll
	}
	return idlePoll
}

// open builds the initial window: the newest bounded span of complete records.
func (s *streamSource) open(event string) (sessions.StreamFrame, error) {
	return s.openWindow(event, nil)
}

// openWindow builds the initial window on one read-only handle.
//
// The stat, the window snapshot, the incremental read and the head/anchor
// capture all run on the same handle. An Agent may legally append between the
// snapshot and the read: the head hash proves the bytes before it did not
// change, so the cursor advances to the prefix actually consumed instead of
// failing the stream. A changed head or a shrinking/replaced file is a genuine
// rewrite and still fails with ErrStaleCursor.
//
// between, when non-nil, runs after the window snapshot but before the read; it
// is the test seam that models a concurrent append or rewrite.
func (s *streamSource) openWindow(event string, between func()) (sessions.StreamFrame, error) {
	file, err := s.openReadOnly()
	if err != nil {
		return sessions.StreamFrame{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return sessions.StreamFrame{}, err
	}
	if !info.Mode().IsRegular() {
		return sessions.StreamFrame{}, fmt.Errorf("会话文件类型已变化")
	}
	size := info.Size()
	headLen := min(size, int64(headHashBytes))
	headBefore, err := readRangeHash(file, 0, headLen)
	if err != nil {
		return sessions.StreamFrame{}, err
	}
	start, err := windowStart(file, size, s.tail)
	if err != nil {
		return sessions.StreamFrame{}, err
	}
	if between != nil {
		between()
	}
	read, err := readIncrementalFrom(file, start)
	if err != nil {
		return sessions.StreamFrame{}, err
	}
	// Re-stat through the same handle: the read may have consumed records
	// appended after the window snapshot. Only a head change, a replacing file
	// or a shrink makes that unsafe.
	after, err := file.Stat()
	if err != nil {
		return sessions.StreamFrame{}, err
	}
	if !os.SameFile(info, after) || after.Size() < size {
		return sessions.StreamFrame{}, sessions.ErrStaleCursor
	}
	if headLen > 0 {
		headAfter, err := readRangeHash(file, 0, headLen)
		if err != nil {
			return sessions.StreamFrame{}, err
		}
		if headAfter != headBefore {
			return sessions.StreamFrame{}, sessions.ErrStaleCursor
		}
	}
	if read.NextOffset > after.Size() {
		// The cursor ended past the bytes the file still has: a truncation
		// raced with the read, not a legal append.
		return sessions.StreamFrame{}, sessions.ErrStaleCursor
	}
	messages, _ := DecodeIncremental(s.adapter, read.Lines)
	frame := sessions.StreamFrame{
		Event:        event,
		Messages:     messages,
		StartOffset:  start,
		NextOffset:   read.NextOffset,
		FileHeadHash: read.FileHeadHash,
		HasOlder:     start > 0,
		TurnState:    s.turnStateFrom(file),
	}
	s.offset = read.NextOffset
	if err := s.captureSource(file); err != nil {
		return sessions.StreamFrame{}, err
	}
	return frame, nil
}

// openReadOnly opens the transcript for reading.
func (s *streamSource) openReadOnly() (*os.File, error) {
	if s.openFile != nil {
		return s.openFile(s.path)
	}
	return os.Open(s.path)
}

// captureSource fixes both a head window and a suffix of the consumed prefix.
// The suffix detects a rewind that preserves session metadata at the head. It
// runs on the read handle so snapshotting never reopens the file.
func (s *streamSource) captureSource(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	s.observed = info
	if s.headLen == 0 && info.Size() > 0 {
		s.headLen = min(info.Size(), int64(headHashBytes))
		s.headHash, err = readRangeHash(file, 0, s.headLen)
		if err != nil {
			return err
		}
	}
	s.anchorEnd = s.offset
	s.anchorHash, err = readRangeHash(file, max(0, s.offset-int64(headHashBytes)), s.offset)
	return err
}

// readRangeHash hashes exactly the bytes in [start,end) of an open file.
func readRangeHash(file *os.File, start, end int64) (string, error) {
	if end < start {
		end = start
	}
	buffer := make([]byte, end-start)
	n, err := file.ReadAt(buffer, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	sum := sha256.Sum256(buffer[:n])
	return hex.EncodeToString(sum[:]), nil
}

// windowStart returns the byte offset of the first complete record inside the
// configured tail window, so a stream never starts inside a record.
func windowStart(file *os.File, size, tail int64) (int64, error) {
	start := size - tail
	if start <= 0 {
		return 0, nil
	}
	// A window exactly on a record boundary must keep that first record.
	var previous [1]byte
	if _, err := file.ReadAt(previous[:], start-1); err != nil {
		return 0, err
	}
	if previous[0] == '\n' {
		return start, nil
	}
	buffer := make([]byte, 64<<10)
	for position := start; position < size; {
		n, err := file.ReadAt(buffer[:min(int64(len(buffer)), size-position)], position)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if index := bytes.IndexByte(buffer[:n], '\n'); index >= 0 {
			return position + int64(index) + 1, nil
		}
		if n == 0 {
			return 0, sessions.ErrStaleCursor
		}
		position += int64(n)
	}
	// The window contains only an unfinished record. Retain its actual start
	// rather than EOF: when its newline arrives it must be decoded as a whole.
	return lineStartBefore(file, start)
}

// readIncrementalFrom reads at most one batch of complete records from offset
// on an already-open handle. It mirrors ReadIncrementalLines for the stream
// hot path, where reopening the file for every poll would be pure waste.
func readIncrementalFrom(file *os.File, offset int64) (IncrementalRead, error) {
	info, err := file.Stat()
	if err != nil {
		return IncrementalRead{}, err
	}
	if !info.Mode().IsRegular() {
		return IncrementalRead{}, fmt.Errorf("会话文件类型已变化")
	}
	size := info.Size()
	headLen := size
	if headLen > headHashBytes {
		headLen = headHashBytes
	}
	head, err := readRangeHash(file, 0, headLen)
	if err != nil {
		return IncrementalRead{}, err
	}
	if offset < 0 {
		offset = 0
	}
	if offset > size {
		return IncrementalRead{NextOffset: 0, FileHeadHash: head, Reset: true}, nil
	}
	if offset == size {
		return IncrementalRead{NextOffset: offset, FileHeadHash: head}, nil
	}
	result := IncrementalRead{NextOffset: offset, FileHeadHash: head}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return IncrementalRead{}, err
	}
	reader := bufio.NewReaderSize(file, 64<<10)
	position := offset
	lines := 0
	for lines < sessions.MaxHistoryBatchMessages {
		lineStart := position
		var line []byte
		over := false
		complete := false
		for {
			part, readErr := reader.ReadSlice('\n')
			position += int64(len(part))
			if len(line)+len(part) > sessions.MaxHistoryBodyBytes {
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
			result.Warnings = append(result.Warnings, sessions.WarningDetail{Kind: string(sessions.Oversized), Message: fmt.Sprintf("单条历史记录超过 %d KiB，正文已省略", sessions.MaxHistoryBodyBytes>>10)})
			result.Lines = append(result.Lines, IncrementalLine{Offset: lineStart, EndOffset: lineEnd, Data: []byte(`{"oversized":true}`)})
			continue
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		lines++
		if len(result.Lines) > 0 && totalLineBytes(result.Lines)+len(line) > sessions.MaxHistoryBodyBytes {
			// The cursor has already consumed the line. Return it as the next
			// batch boundary by restoring the offset; the next call rereads it.
			result.NextOffset = lineStart
			break
		}
		result.Lines = append(result.Lines, IncrementalLine{Offset: lineStart, EndOffset: lineEnd, Data: line})
	}
	return result, nil
}

// poll reads records written since the last frame.
func (s *streamSource) poll(ctx context.Context) (sessions.StreamFrame, bool, error) {
	if s.offset < 0 {
		frame, err := s.open("backlog")
		return frame, true, err
	}
	s.maybeMaterialize(ctx)
	// One stat decides the common case: an idle stream never opens the file.
	info, err := os.Stat(s.path)
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	if s.observed != nil && os.SameFile(s.observed, info) &&
		info.Size() == s.observed.Size() && info.ModTime().Equal(s.observed.ModTime()) {
		return sessions.StreamFrame{}, false, nil
	}
	// The file changed. Open it once and do head, anchor, incremental read and
	// the next snapshot on that handle.
	file, err := s.openReadOnly()
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	if s.observed != nil && (!os.SameFile(s.observed, current) || current.Size() < s.observed.Size()) {
		return s.reopen("原生会话文件已被替换或截断，已重建视图")
	}
	head, err := readRangeHash(file, 0, s.headLen)
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	anchor, err := readRangeHash(file, max(0, s.anchorEnd-int64(headHashBytes)), s.anchorEnd)
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	if (s.headHash != "" && head != s.headHash) || (s.anchorHash != "" && anchor != s.anchorHash) {
		return s.reopen("原生会话文件已被重写，已重建视图")
	}
	read, err := readIncrementalFrom(file, s.offset)
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	if read.Reset {
		return s.reopen("原生会话文件已被截断，已重建视图")
	}
	if len(read.Lines) == 0 {
		// Empty/half-written files still establish a head and an observed size;
		// otherwise streams opened on an empty file never detect later rewrites.
		s.offset = read.NextOffset
		return sessions.StreamFrame{}, false, s.captureSource(file)
	}
	messages, _ := DecodeIncremental(s.adapter, read.Lines)
	s.offset = read.NextOffset
	if err := s.captureSource(file); err != nil {
		return sessions.StreamFrame{}, false, err
	}
	s.lastChange = time.Now()
	return sessions.StreamFrame{
		Event:        "append",
		Messages:     messages,
		NextOffset:   read.NextOffset,
		FileHeadHash: read.FileHeadHash,
		TurnState:    s.turnStateFrom(file),
	}, true, nil
}

// maybeMaterialize refreshes the derived log for a materializing adapter at
// most once per MaterializeInterval. Errors are ignored so the previous valid
// derived file continues to stream.
func (s *streamSource) maybeMaterialize(ctx context.Context) {
	if s.derivedDir == "" || s.home == "" || s.sessionID == "" {
		return
	}
	materializer, ok := s.adapter.(sessions.TranscriptMaterializer)
	if !ok {
		return
	}
	if !s.lastMaterialize.IsZero() && time.Since(s.lastMaterialize) < s.materializeInterval {
		return
	}
	matCtx, cancel := context.WithTimeout(ctx, streamMaterializeTimeout)
	defer cancel()
	_, _ = materializer.MaterializeSession(matCtx, s.home, DerivedRoot(s.derivedDir, s.adapter.Name(), s.home), s.sessionID)
	s.lastMaterialize = time.Now()
}

// reopen rebuilds the initial window after the native file changed identity.
func (s *streamSource) reopen(reason string) (sessions.StreamFrame, bool, error) {
	s.headLen = 0
	s.headHash = ""
	frame, err := s.open("reset")
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	frame.Reason = reason
	return frame, true, nil
}

// turnStateFrom derives the coarse activity from the tail of the open file. An
// adapter that does not implement the inspector simply reports no state.
func (s *streamSource) turnStateFrom(file *os.File) sessions.TurnState {
	inspector, ok := s.adapter.(interface {
		DeriveTurnState([]byte) sessions.TurnState
	})
	if !ok {
		return ""
	}
	return tailTurnStateFrom(file, inspector)
}
