package sessionfs

import (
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
	start, size, err := s.windowStart()
	if err != nil {
		return sessions.StreamFrame{}, err
	}
	read, err := ReadIncrementalLines(s.path, start)
	if err != nil {
		return sessions.StreamFrame{}, err
	}
	messages, _ := DecodeIncremental(s.adapter, read.Lines)
	frame := sessions.StreamFrame{
		Event:        event,
		Messages:     messages,
		StartOffset:  start,
		NextOffset:   read.NextOffset,
		FileHeadHash: read.FileHeadHash,
		HasOlder:     start > 0,
		TurnState:    s.turnState(),
	}
	if read.NextOffset > size {
		// The file was rewritten between stat and read; ask for a fresh open.
		return sessions.StreamFrame{}, sessions.ErrStaleCursor
	}
	s.offset = read.NextOffset
	if err := s.captureSource(); err != nil {
		return sessions.StreamFrame{}, err
	}
	return frame, nil
}

// captureSource fixes both a head window and a suffix of the consumed prefix.
// The suffix detects a rewind that preserves session metadata at the head.
func (s *streamSource) captureSource() error {
	info, err := os.Stat(s.path)
	if err != nil {
		return err
	}
	s.observed = info
	if s.headLen == 0 && info.Size() > 0 {
		s.headLen = min(info.Size(), int64(headHashBytes))
		s.headHash, err = s.prefixHash()
		if err != nil {
			return err
		}
	}
	s.anchorEnd = s.offset
	s.anchorHash, err = s.rangeHash(max(0, s.offset-int64(headHashBytes)), s.offset)
	return err
}

func (s *streamSource) rangeHash(start, end int64) (string, error) {
	file, err := os.Open(s.path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	buffer := make([]byte, end-start)
	n, err := file.ReadAt(buffer, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	sum := sha256.Sum256(buffer[:n])
	return hex.EncodeToString(sum[:]), nil
}

// prefixHash hashes exactly the fixed head window captured at open time.
func (s *streamSource) prefixHash() (string, error) {
	if s.headLen <= 0 {
		return "", nil
	}
	file, err := os.Open(s.path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	buffer := make([]byte, s.headLen)
	n, err := file.ReadAt(buffer, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	sum := sha256.Sum256(buffer[:n])
	return hex.EncodeToString(sum[:]), nil
}

// windowStart returns the byte offset of the first complete record inside the
// configured tail window, so a stream never starts inside a record.
func (s *streamSource) windowStart() (int64, int64, error) {
	info, err := os.Stat(s.path)
	if err != nil {
		return 0, 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, 0, fmt.Errorf("会话文件类型已变化")
	}
	size := info.Size()
	start := size - s.tail
	if start <= 0 {
		return 0, size, nil
	}
	file, err := os.Open(s.path)
	if err != nil {
		return 0, 0, err
	}
	defer file.Close()
	// A window exactly on a record boundary must keep that first record.
	var previous [1]byte
	if _, err := file.ReadAt(previous[:], start-1); err != nil {
		return 0, 0, err
	}
	if previous[0] == '\n' {
		return start, size, nil
	}
	buffer := make([]byte, 64<<10)
	for position := start; position < size; {
		n, err := file.ReadAt(buffer[:min(int64(len(buffer)), size-position)], position)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, 0, err
		}
		if index := bytes.IndexByte(buffer[:n], '\n'); index >= 0 {
			return position + int64(index) + 1, size, nil
		}
		if n == 0 {
			return 0, 0, sessions.ErrStaleCursor
		}
		position += int64(n)
	}
	// The window contains only an unfinished record. Retain its actual start
	// rather than EOF: when its newline arrives it must be decoded as a whole.
	recordStart, err := lineStartBefore(file, start)
	return recordStart, size, err
}

// poll reads records written since the last frame.
func (s *streamSource) poll(ctx context.Context) (sessions.StreamFrame, bool, error) {
	if s.offset < 0 {
		frame, err := s.open("backlog")
		return frame, true, err
	}
	s.maybeMaterialize(ctx)
	info, err := os.Stat(s.path)
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	if s.observed != nil && (!os.SameFile(s.observed, info) || info.Size() < s.observed.Size()) {
		return s.reopen("原生会话文件已被替换或截断，已重建视图")
	}
	current, err := s.prefixHash()
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	anchor, err := s.rangeHash(max(0, s.anchorEnd-int64(headHashBytes)), s.anchorEnd)
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	if (s.headHash != "" && current != s.headHash) || (s.anchorHash != "" && anchor != s.anchorHash) {
		return s.reopen("原生会话文件已被重写，已重建视图")
	}
	read, err := ReadIncrementalLines(s.path, s.offset)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sessions.StreamFrame{}, false, err
		}
		return sessions.StreamFrame{}, false, err
	}
	if read.Reset {
		return s.reopen("原生会话文件已被截断，已重建视图")
	}
	if len(read.Lines) == 0 {
		// Empty/half-written files still establish a head and an observed size;
		// otherwise streams opened on an empty file never detect later rewrites.
		s.offset = read.NextOffset
		return sessions.StreamFrame{}, false, s.captureSource()
	}
	messages, _ := DecodeIncremental(s.adapter, read.Lines)
	s.offset = read.NextOffset
	if err := s.captureSource(); err != nil {
		return sessions.StreamFrame{}, false, err
	}
	s.lastChange = time.Now()
	return sessions.StreamFrame{
		Event:        "append",
		Messages:     messages,
		NextOffset:   read.NextOffset,
		FileHeadHash: read.FileHeadHash,
		TurnState:    s.turnState(),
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

// turnState derives the coarse activity from the file tail. An adapter that
// does not implement the inspector simply reports no state.
func (s *streamSource) turnState() sessions.TurnState {
	inspector, ok := s.adapter.(interface {
		DeriveTurnState([]byte) sessions.TurnState
	})
	if !ok {
		return ""
	}
	return tailTurnState(s.path, inspector)
}
