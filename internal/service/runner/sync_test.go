package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/local"
	"agentrepo/internal/service/hub"
)

const syncTestSessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

func TestSeedHistoryUsesHubCursorAsAuthority(t *testing.T) {
	syncer := &workspaceSync{cursors: map[string]historyCursor{
		"restored": {offset: 900, head: "local-head", records: 9},
		"deleted":  {offset: 700, head: "deleted-head", records: 7},
	}}
	syncer.seedHistory(map[string]model.HistoryCursor{
		"restored": {Offset: 120, FileHeadHash: "hub-head", SyncedRecords: 2},
	})

	syncer.mu.Lock()
	got := syncer.cursors
	syncer.mu.Unlock()
	if got["restored"].offset != 120 || got["restored"].head != "hub-head" || got["restored"].records != 2 {
		t.Fatalf("Hub cursor was not applied exactly: %+v", got["restored"])
	}
	if _, ok := got["deleted"]; ok {
		t.Fatalf("deleted Hub cursor remained: %+v", got)
	}
}

func TestHelloAckCarriesFileHeadIntoLocalCursor(t *testing.T) {
	var frame model.RunnerFrame
	if err := json.Unmarshal([]byte(`{"type":"hello_ack","historyCursors":{"session":{"offset":42,"fileHeadHash":"head-42","syncedRecords":3}}}`), &frame); err != nil {
		t.Fatal(err)
	}
	syncer := &workspaceSync{cursors: map[string]historyCursor{}}
	syncer.seedHistory(frame.HistoryCursors)
	syncer.mu.Lock()
	got := syncer.cursors["session"]
	syncer.mu.Unlock()
	if got.offset != 42 || got.head != "head-42" || got.records != 3 {
		t.Fatalf("hello_ack cursor = %+v", got)
	}
}

func TestSendHistoryAcknowledgesBatchWithOnlyIgnoredRecords(t *testing.T) {
	home := t.TempDir()
	writeSyncTestSession(t, home,
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": syncTestSessionID, "cwd": t.TempDir()}},
	)
	syncer := newWorkspaceSync(&Client{CodexHome: home}, "device-sync-test")
	frame := sendOneHistoryBatchForTest(t, syncer)
	if frame.Type != "history_batch" || len(frame.Messages) != 0 {
		t.Fatalf("ignored-only batch = %+v", frame)
	}
	if frame.EndOffset <= frame.StartOffset || frame.SyncedRecords != 1 {
		t.Fatalf("ignored-only batch did not advance: %+v", frame)
	}
	if frame.FileHeadHash == "" {
		t.Fatal("ignored-only batch lost file head")
	}
}

func TestSendHistoryResetsWhenHubFileHeadDiffers(t *testing.T) {
	home := t.TempDir()
	path := writeSyncTestSession(t, home,
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": syncTestSessionID, "cwd": t.TempDir()}},
		map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type": "message", "role": "user",
				"content": []any{map[string]string{"type": "input_text", "text": "从头恢复"}},
			},
		},
	)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	metaEnd := int64(strings.IndexByte(string(data), '\n') + 1)
	syncer := newWorkspaceSync(&Client{CodexHome: home}, "device-sync-test")
	syncer.seedHistory(map[string]model.HistoryCursor{
		local.Key("codex", syncTestSessionID): {Offset: metaEnd, FileHeadHash: "stale-head", SyncedRecords: 1},
	})
	frame := sendOneHistoryBatchForTest(t, syncer)
	if !frame.Reset || frame.StartOffset != 0 {
		t.Fatalf("head mismatch did not reset from zero: %+v", frame)
	}
	if len(frame.Messages) != 1 || frame.Messages[0].Text != "从头恢复" {
		t.Fatalf("reset batch did not include the prefix: %+v", frame.Messages)
	}
}

func TestSendHistoryOversizedLineUsesPlaceholderAndAdvances(t *testing.T) {
	home := t.TempDir()
	path := writeSyncTestSession(t, home,
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": syncTestSessionID, "cwd": t.TempDir()}},
		map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type": "message", "role": "user",
				"content": []any{map[string]string{"type": "input_text", "text": strings.Repeat("x", 1<<20)}},
			},
		},
	)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	syncer := newWorkspaceSync(&Client{CodexHome: home}, "device-sync-test")
	frame := sendOneHistoryBatchForTest(t, syncer)
	if err := hub.ValidateHistoryBatch(frame); err != nil {
		t.Fatalf("Hub rejected Runner placeholder batch: %v", err)
	}
	if len(frame.Messages) != 1 || frame.Messages[0].Text != "[超大记录已省略]" {
		t.Fatalf("oversized line was not replaced: %+v", frame.Messages)
	}
	if len(frame.Warnings) != 1 || frame.Warnings[0].Kind != "oversized" {
		t.Fatalf("oversized line warning = %+v", frame.Warnings)
	}
	if frame.EndOffset != info.Size() || frame.SyncedRecords != 2 {
		t.Fatalf("oversized line did not advance cursor: end=%d size=%d records=%d", frame.EndOffset, info.Size(), frame.SyncedRecords)
	}
	syncer.mu.Lock()
	cursor := syncer.cursors[local.Key("codex", syncTestSessionID)]
	syncer.mu.Unlock()
	if cursor.offset != info.Size() {
		t.Fatalf("local cursor = %+v", cursor)
	}
}

func sendOneHistoryBatchForTest(t *testing.T, syncer *workspaceSync) model.RunnerFrame {
	t.Helper()
	received := make(chan model.RunnerFrame, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var frame model.RunnerFrame
		if json.Unmarshal(data, &frame) != nil {
			return
		}
		received <- frame
		ack, _ := json.Marshal(model.RunnerFrame{Type: "history_ack", SessionKey: frame.SessionKey, CommittedOffset: frame.EndOffset, SyncedRecords: frame.SyncedRecords})
		_ = conn.Write(r.Context(), websocket.MessageText, ack)
	}))
	defer srv.Close()
	endpoint := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	acks := make(chan historyAck, 1)
	go func() {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var frame model.RunnerFrame
		if json.Unmarshal(data, &frame) == nil {
			acks <- historyAck{sessionKey: frame.SessionKey, offset: frame.CommittedOffset, records: frame.SyncedRecords}
		}
	}()
	if err := syncer.sendHistory(ctx, conn, acks); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		return frame
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return model.RunnerFrame{}
	}
}

func writeSyncTestSession(t *testing.T, home string, records ...map[string]any) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "11", "02", "rollout.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, record := range records {
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(append(data, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	return path
}
