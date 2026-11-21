package sessionfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agentcatalog"
	sessions "agentrepo/internal/sessions"
)

func streamSession(t *testing.T, path string) sessions.Session {
	t.Helper()
	return sessions.Session{Key: "claude:" + path, Agent: "claude", File: path, CWD: t.TempDir()}
}

func claudeTurn(text string) string {
	line, err := jsonMarshal(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": text}},
		},
	})
	if err != nil {
		panic(err)
	}
	return line + "\n"
}

func openStream(t *testing.T, path string) sessions.SessionStream {
	t.Helper()
	stream, err := Streamer{Adapters: agentcatalog.Default().Transcripts()}.OpenStream(streamSession(t, path), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	return stream
}

func nextFrame(t *testing.T, stream sessions.SessionStream) sessions.StreamFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		frame, ok, err := stream.Next(ctx)
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		if ok {
			return frame
		}
	}
}

func TestStreamBacklogThenAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	body := claudeTurn("第一句") + claudeTurn("第二句")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	stream := openStream(t, path)

	backlog := nextFrame(t, stream)
	if backlog.Event != "backlog" {
		t.Fatalf("first event = %q", backlog.Event)
	}
	if len(backlog.Messages) != 2 {
		t.Fatalf("backlog messages = %d", len(backlog.Messages))
	}
	if backlog.Messages[0].Text != "第一句" || backlog.Messages[0].Meta != nil {
		t.Fatalf("unexpected first message: %+v", backlog.Messages[0])
	}
	if backlog.NextOffset != int64(len(body)) {
		t.Fatalf("nextOffset = %d, want %d", backlog.NextOffset, len(body))
	}
	if backlog.TurnState != sessions.TurnIdle {
		t.Fatalf("turnState = %q", backlog.TurnState)
	}

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(claudeTurn("第三句")); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	appendFrame := nextFrame(t, stream)
	if appendFrame.Event != "append" || len(appendFrame.Messages) != 1 {
		t.Fatalf("unexpected append frame: %+v", appendFrame)
	}
	if appendFrame.Messages[0].Text != "第三句" {
		t.Fatalf("text = %q", appendFrame.Messages[0].Text)
	}
}

func TestStreamIgnoresHalfWrittenRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(claudeTurn("完整")), 0o600); err != nil {
		t.Fatal(err)
	}
	stream := openStream(t, path)
	if got := nextFrame(t, stream); len(got.Messages) != 1 {
		t.Fatalf("backlog = %+v", got)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	half := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"半行`
	if _, err := file.WriteString(half); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	for {
		frame, ok, err := stream.Next(ctx)
		if err != nil {
			break // the half-written record was never decoded
		}
		if ok && len(frame.Messages) > 0 {
			t.Fatalf("half-written record leaked: %+v", frame)
		}
	}

	appendRest(t, path)
	frame := nextFrame(t, stream)
	if len(frame.Messages) != 1 || !strings.Contains(frame.Messages[0].Text, "半行") {
		t.Fatalf("completed record missing: %+v", frame)
	}
}

func appendRest(t *testing.T, path string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString("\"}]}}\n"); err != nil {
		t.Fatal(err)
	}
}

func TestStreamResetsWhenFileIsRewritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(claudeTurn("原始对话")), 0o600); err != nil {
		t.Fatal(err)
	}
	stream := openStream(t, path)
	nextFrame(t, stream)

	if err := os.WriteFile(path, []byte(claudeTurn("重写后的对话")), 0o600); err != nil {
		t.Fatal(err)
	}
	frame := nextFrame(t, stream)
	if frame.Event != "reset" {
		t.Fatalf("event = %q, want reset", frame.Event)
	}
	if len(frame.Messages) != 1 || frame.Messages[0].Text != "重写后的对话" {
		t.Fatalf("reset window = %+v", frame.Messages)
	}
	if frame.Reason == "" {
		t.Fatal("reset must explain itself")
	}
}

func TestStreamReportsRunningToolFromTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	tool := `{"type":"assistant","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}` + "\n"
	if err := os.WriteFile(path, []byte(claudeTurn("先看看")+tool), 0o600); err != nil {
		t.Fatal(err)
	}
	frame := nextFrame(t, openStream(t, path))
	if frame.TurnState != sessions.TurnRunningTool {
		t.Fatalf("turnState = %q", frame.TurnState)
	}
	if frame.Messages[1].Meta.Kind != sessions.BlockToolCall || frame.Messages[1].Meta.CallID != "t1" {
		t.Fatalf("tool block = %+v", frame.Messages[1].Meta)
	}
}

func TestStreamWindowSkipsEntireLargeRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	large := claudeTurn(strings.Repeat("x", 300<<10))
	latest := claudeTurn("latest")
	if err := os.WriteFile(path, []byte(large+latest), 0600); err != nil {
		t.Fatal(err)
	}
	frame := nextFrame(t, openStream(t, path))
	if len(frame.Messages) != 1 || frame.Messages[0].Text != "latest" || frame.StartOffset != int64(len(large)) {
		t.Fatalf("window = %+v", frame)
	}
}

func TestStreamWindowPreservesUnfinishedRecordStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	first := claudeTurn("older")
	complete := claudeTurn(strings.Repeat("x", 300<<10))
	partial := strings.TrimSuffix(complete, "\n")
	if err := os.WriteFile(path, []byte(first+partial), 0600); err != nil {
		t.Fatal(err)
	}
	source := openStream(t, path)
	frame := nextFrame(t, source)
	if len(frame.Messages) != 0 || frame.NextOffset != int64(len(first)) {
		t.Fatalf("unfinished cursor = %+v", frame)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString("\n")
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	frame = nextFrame(t, source)
	if frame.Event != "append" || len(frame.Messages) != 1 || len(frame.Messages[0].Text) != 300<<10 {
		t.Fatalf("completed window messages=%d cursor=%d", len(frame.Messages), frame.NextOffset)
	}
}

func TestStreamEmptyInitialFileStillDetectsRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	source := openStream(t, path)
	nextFrame(t, source)
	if err := os.WriteFile(path, []byte(claudeTurn("first")), 0600); err != nil {
		t.Fatal(err)
	}
	if frame := nextFrame(t, source); frame.Event != "append" {
		t.Fatalf("first append = %+v", frame)
	}
	if err := os.WriteFile(path, []byte(claudeTurn("other")), 0600); err != nil {
		t.Fatal(err)
	}
	// "first" and "other" have the same length. Make the rewrite's mtime strictly
	// newer so the idle-poll short-circuit cannot legitimately see the same
	// metadata generation on filesystems with coarse timestamp resolution.
	stamp := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if frame := nextFrame(t, source); frame.Event != "reset" || frame.Messages[0].Text != "other" {
		t.Fatalf("rewrite = %+v", frame)
	}
}

func TestStreamRewindPreservingHeadResets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	head := claudeTurn(strings.Repeat("h", 1024))
	if err := os.WriteFile(path, []byte(head+claudeTurn("before")), 0600); err != nil {
		t.Fatal(err)
	}
	source := openStream(t, path)
	nextFrame(t, source)
	if err := os.WriteFile(path, []byte(head+claudeTurn("after!")), 0600); err != nil {
		t.Fatal(err)
	}
	// "before" and "after!" have the same length. A rewrite that preserves the
	// size must still look like a new generation; some Windows CI filesystems
	// report the old timestamp for an immediate second write.
	stamp := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	frame := nextFrame(t, source)
	if frame.Event != "reset" || frame.Messages[len(frame.Messages)-1].Text != "after!" {
		t.Fatalf("rewind = %+v", frame)
	}
}

func appendRecord(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(claudeTurn(text)); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// A file that grows between the window snapshot and the read is an Agent
// appending, not a rewrite: the stream must consume the appended bytes and move
// the cursor to what it actually read.
func TestStreamAllowsAppendDuringOpenWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	first := claudeTurn("窗口内的记录")
	if err := os.WriteFile(path, []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	source := openStream(t, path).(*streamSource)
	frame, err := source.openWindow("backlog", func() {
		appendRecord(t, path, "打开窗口期间追加")
	})
	if err != nil {
		if errors.Is(err, sessions.ErrStaleCursor) {
			t.Fatalf("legal append was reported as a stale cursor: %v", err)
		}
		t.Fatal(err)
	}
	if len(frame.Messages) != 2 || frame.Messages[1].Text != "打开窗口期间追加" {
		t.Fatalf("frame messages = %+v", frame.Messages)
	}
	if want := int64(len(first) + len(claudeTurn("打开窗口期间追加"))); frame.NextOffset != want {
		t.Fatalf("nextOffset = %d, want %d", frame.NextOffset, want)
	}
	if source.offset != frame.NextOffset {
		t.Fatalf("cursor = %d, want %d", source.offset, frame.NextOffset)
	}
}

// A rewrite (changed head) or a truncation between the snapshot and the read is
// still a genuine stale cursor.
func TestStreamOpenWindowStillRejectsRewrite(t *testing.T) {
	t.Run("rewritten head", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "session.jsonl")
		if err := os.WriteFile(path, []byte(claudeTurn("原始内容")), 0600); err != nil {
			t.Fatal(err)
		}
		source := openStream(t, path).(*streamSource)
		_, err := source.openWindow("backlog", func() {
			if err := os.WriteFile(path, []byte(claudeTurn("完全不同的重写内容")), 0600); err != nil {
				t.Fatal(err)
			}
		})
		if !errors.Is(err, sessions.ErrStaleCursor) {
			t.Fatalf("rewrite error = %v, want ErrStaleCursor", err)
		}
	})

	t.Run("truncated file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "session.jsonl")
		long := claudeTurn(strings.Repeat("h", 1024))
		if err := os.WriteFile(path, []byte(long), 0600); err != nil {
			t.Fatal(err)
		}
		source := openStream(t, path).(*streamSource)
		_, err := source.openWindow("backlog", func() {
			// Keep the same head prefix but lose the tail: only the size proves
			// this is a rewrite.
			if err := os.WriteFile(path, []byte(long[:300]), 0600); err != nil {
				t.Fatal(err)
			}
		})
		if !errors.Is(err, sessions.ErrStaleCursor) {
			t.Fatalf("truncation error = %v, want ErrStaleCursor", err)
		}
	})
}

// An idle stream must decide "nothing changed" from metadata alone and never
// reopen the transcript.
func TestStreamIdlePollDoesNotReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(claudeTurn("第一句")), 0600); err != nil {
		t.Fatal(err)
	}
	source := openStream(t, path).(*streamSource)
	nextFrame(t, source)

	opens := 0
	source.openFile = func(path string) (*os.File, error) {
		opens++
		return os.Open(path)
	}
	for i := 0; i < 5; i++ {
		frame, ok, err := source.poll(context.Background())
		if err != nil {
			t.Fatalf("idle poll %d: %v", i, err)
		}
		if ok {
			t.Fatalf("idle poll %d produced a frame: %+v", i, frame)
		}
	}
	if opens != 0 {
		t.Fatalf("idle poll reopened the transcript %d times", opens)
	}
}

// A changed stream must validate and read through a single handle.
func TestStreamAppendPollUsesOneHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(claudeTurn("第一句")), 0600); err != nil {
		t.Fatal(err)
	}
	source := openStream(t, path).(*streamSource)
	nextFrame(t, source)

	opens := 0
	source.openFile = func(path string) (*os.File, error) {
		opens++
		return os.Open(path)
	}
	appendRecord(t, path, "第二句")
	frame, ok, err := source.poll(context.Background())
	if err != nil || !ok {
		t.Fatalf("append poll = %+v ok=%v err=%v", frame, ok, err)
	}
	if len(frame.Messages) != 1 || frame.Messages[0].Text != "第二句" {
		t.Fatalf("append frame = %+v", frame)
	}
	if opens != 1 {
		t.Fatalf("append poll opened the transcript %d times, want 1", opens)
	}
}

// Active appends must keep producing append frames with no false reset or stale
// cursor, even when the writer keeps growing the file.
func TestStreamActiveAppendNeverResets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(claudeTurn("起始")), 0600); err != nil {
		t.Fatal(err)
	}
	source := openStream(t, path)
	if frame := nextFrame(t, source); frame.Event != "backlog" {
		t.Fatalf("first frame = %+v", frame)
	}
	for i := 0; i < 12; i++ {
		text := fmt.Sprintf("追加记录 %d", i)
		appendRecord(t, path, text)
		frame := nextFrame(t, source)
		if frame.Event != "append" {
			t.Fatalf("append %d event = %q", i, frame.Event)
		}
		if len(frame.Messages) != 1 || frame.Messages[0].Text != text {
			t.Fatalf("append %d frame = %+v", i, frame)
		}
	}
}
