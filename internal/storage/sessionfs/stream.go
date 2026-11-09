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
)

// Streamer opens live transcript streams. It is a capability the composition
// root wires from the same adapter list the catalog uses.
type Streamer struct {
	Adapters []sessions.TranscriptAdapter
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
	return &streamSource{
		path:       session.File,
		adapter:    adapter,
		tail:       tailBytes,
		offset:     -1,
		lastChange: time.Now(),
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
	path       string
	adapter    sessions.TranscriptAdapter
	tail       int64
	offset     int64
	headHash   string
	headLen    int64
	started    bool
	lastChange time.Time
	closed     bool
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
		frame, ok, err := s.poll()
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
	// The head window is fixed at open time. Hashing "the first 512 bytes of
	// the current size" would change on every append to a short file and turn
	// each new record into a spurious reset.
	if s.headLen == 0 {
		s.headLen = size
		if s.headLen > headHashBytes {
			s.headLen = headHashBytes
		}
		s.headHash, err = s.prefixHash()
		if err != nil {
			return sessions.StreamFrame{}, err
		}
	}
	return frame, nil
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
	buffer := make([]byte, 64<<10)
	n, err := file.ReadAt(buffer, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, err
	}
	index := bytes.IndexByte(buffer[:n], '\n')
	if index < 0 {
		// The tail window is entirely inside one record; start after it so the
		// stream never decodes half a record.
		return size, size, nil
	}
	return start + int64(index) + 1, size, nil
}

// poll reads records written since the last frame.
func (s *streamSource) poll() (sessions.StreamFrame, bool, error) {
	if s.offset < 0 {
		frame, err := s.open("backlog")
		return frame, true, err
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
	current, err := s.prefixHash()
	if err != nil {
		return sessions.StreamFrame{}, false, err
	}
	if s.headHash != "" && current != s.headHash {
		// The file was rewritten in place (for example by /rewind): every
		// offset after this point is meaningless, so the window is rebuilt.
		return s.reopen("原生会话文件已被重写，已重建视图")
	}
	if len(read.Lines) == 0 {
		return sessions.StreamFrame{}, false, nil
	}
	messages, _ := DecodeIncremental(s.adapter, read.Lines)
	s.offset = read.NextOffset
	s.lastChange = time.Now()
	return sessions.StreamFrame{
		Event:        "append",
		Messages:     messages,
		NextOffset:   read.NextOffset,
		FileHeadHash: read.FileHeadHash,
		TurnState:    s.turnState(),
	}, true, nil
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
