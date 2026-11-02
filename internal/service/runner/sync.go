package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/gitmeta"
	"agentrepo/internal/repository/local"
	"agentrepo/internal/repository/native"
	"agentrepo/internal/repository/redact"
	"github.com/coder/websocket"
)

type workspaceSync struct {
	catalog  *local.Catalog
	deviceID string
	digest   [32]byte
	mu       sync.Mutex
	cursors  map[string]historyCursor
}

type historyCursor struct {
	offset  int64
	head    string
	records int64
}
type historyAck struct {
	sessionKey      string
	offset, records int64
}

func (s *workspaceSync) resetHistory() {
	s.mu.Lock()
	s.cursors = map[string]historyCursor{}
	s.mu.Unlock()
}

func (s *workspaceSync) seedHistory(cursors map[string]model.HistoryCursor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The Hub owns the durable boundary. Replacing the complete map also
	// handles a restored/recreated Hub cursor that moved backwards and a
	// session whose cursor was deleted there.
	s.cursors = make(map[string]historyCursor, len(cursors))
	for key, cursor := range cursors {
		s.cursors[key] = historyCursor{offset: cursor.Offset, head: cursor.FileHeadHash, records: cursor.SyncedRecords}
	}
}

func newWorkspaceSync(c *Client, deviceID string) *workspaceSync {
	roots := []model.Root{}
	if c.CodexHome != "" {
		roots = append(roots, model.Root{Agent: "codex", Home: c.CodexHome})
	}
	if c.ClaudeHome != "" {
		roots = append(roots, model.Root{Agent: "claude", Home: c.ClaudeHome})
	}
	return &workspaceSync{catalog: local.New(roots), deviceID: deviceID, cursors: map[string]historyCursor{}}
}

// sendHistory tails complete JSONL records, redacts decoded copies and waits
// for the Hub's durable acknowledgement before moving each local cursor.
func (s *workspaceSync) sendHistory(ctx context.Context, conn *websocket.Conn, acks <-chan historyAck) error {
	items, _ := s.catalog.Refresh()
	for _, item := range items {
		adapter, ok := native.For(item.Agent)
		if !ok || item.File == "" {
			continue
		}
		s.mu.Lock()
		cursor := s.cursors[item.Key]
		s.mu.Unlock()
		read, err := local.ReadIncrementalLines(item.File, cursor.offset)
		if err != nil {
			continue
		}
		reset := read.Reset || (cursor.head != "" && read.FileHeadHash != cursor.head)
		if reset {
			read, err = local.ReadIncrementalLines(item.File, 0)
			if err != nil {
				continue
			}
			cursor.offset = 0
			cursor.records = 0
		}
		if len(read.Lines) == 0 {
			if read.Reset {
				s.mu.Lock()
				s.cursors[item.Key] = historyCursor{}
				s.mu.Unlock()
			}
			continue
		}
		messages, warnings := local.DecodeIncremental(adapter, read.Lines)
		warnings = append(warnings, read.Warnings...)
		// A complete batch may contain only native records that this adapter
		// intentionally ignores. It still has to be acknowledged so the byte
		// cursor advances past those records.
		if len(read.Lines) == 0 && read.NextOffset == cursor.offset {
			continue
		}
		frame := model.RunnerFrame{Type: "history_batch", SessionKey: item.Key, RepoKey: item.RepoKey, FileHeadHash: read.FileHeadHash, StartOffset: cursor.offset, EndOffset: read.NextOffset, SyncedRecords: cursor.records + int64(len(read.Lines)), Reset: reset, Messages: messages, Warnings: warnings}
		body, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = conn.Write(writeCtx, websocket.MessageText, body)
		cancel()
		if err != nil {
			return err
		}
		ack, err := waitHistoryAck(ctx, acks, item.Key)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.cursors[item.Key] = historyCursor{offset: ack.offset, head: read.FileHeadHash, records: ack.records}
		s.mu.Unlock()
	}
	return nil
}

func waitHistoryAck(ctx context.Context, acks <-chan historyAck, key string) (historyAck, error) {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case ack := <-acks:
			if ack.sessionKey == key {
				return ack, nil
			}
		case <-ctx.Done():
			return historyAck{}, ctx.Err()
		case <-deadline.C:
			return historyAck{}, fmt.Errorf("历史批次确认超时")
		}
	}
}

func (s *workspaceSync) send(ctx context.Context, conn *websocket.Conn, force bool) error {
	items, _ := s.catalog.Refresh()
	items, workspaces := gitmeta.Enrich(ctx, s.deviceID, items)
	for i := range items {
		items[i].Title = redact.Text(items[i].Title)
	}
	// Observation times do not make an otherwise unchanged snapshot different.
	for i := range workspaces {
		workspaces[i].UpdatedAt = time.Time{}
	}
	frame := model.RunnerFrame{Type: "workspaces", Sessions: items, Workspaces: workspaces}
	body, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(body)
	if !force && digest == s.digest {
		return nil
	}
	for i := range frame.Workspaces {
		frame.Workspaces[i].UpdatedAt = time.Now().UTC()
	}
	body, err = json.Marshal(frame)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := conn.Write(writeCtx, websocket.MessageText, body); err != nil {
		return err
	}
	s.digest = digest
	return nil
}
