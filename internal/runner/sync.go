package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
)

type workspaceSync struct {
	runClaim          func(string) (*sessions.RunClaim, bool)
	source            WorkspaceSource
	deviceID          string
	digest            [32]byte
	adapters          map[string]sessions.TranscriptAdapter
	readIncremental   func(string, int64) (IncrementalRead, error)
	decodeIncremental func(sessions.TranscriptAdapter, []IncrementalLine) ([]sessions.SyncedMessage, []sessions.WarningDetail)
	redactText        func(string) string
	mu                sync.Mutex
	cursors           map[string]historyCursor
}

type historyCursor struct {
	offset  int64
	head    string
	records int64
}
type historyAck struct {
	sessionKey      string
	offset, records int64
	err             error
}

func (s *workspaceSync) flush(ctx context.Context, conn Control, acks <-chan historyAck, key string) (sessions.HistoryCursor, error) {
	items, _, err := s.source.Snapshot(ctx, s.deviceID)
	if err != nil {
		return sessions.HistoryCursor{}, err
	}
	var file string
	for _, item := range items {
		if item.Key == key {
			file = item.File
		}
	}
	if file == "" {
		return sessions.HistoryCursor{}, fmt.Errorf("缺少最终历史文件")
	}
	for {
		if err := ctx.Err(); err != nil {
			return sessions.HistoryCursor{}, err
		}
		s.mu.Lock()
		before := s.cursors[key].offset
		s.mu.Unlock()
		if err := s.sendHistory(ctx, conn, acks); err != nil {
			return sessions.HistoryCursor{}, err
		}
		s.mu.Lock()
		cursor := s.cursors[key]
		s.mu.Unlock()
		info, err := os.Stat(file)
		if err != nil {
			return sessions.HistoryCursor{}, err
		}
		if cursor.offset == info.Size() && cursor.head != "" {
			return sessions.HistoryCursor{Offset: cursor.offset, FileHeadHash: cursor.head, SyncedRecords: cursor.records}, nil
		}
		if cursor.offset <= before {
			return sessions.HistoryCursor{}, fmt.Errorf("最终历史未完全落盘或末行未闭合")
		}
	}
}

type IncrementalLine struct {
	Offset, EndOffset int64
	Data              []byte
}
type IncrementalRead struct {
	Lines        []IncrementalLine
	NextOffset   int64
	FileHeadHash string
	Reset        bool
	Warnings     []sessions.WarningDetail
}

func (s *workspaceSync) resetHistory() {
	s.mu.Lock()
	s.cursors = map[string]historyCursor{}
	s.mu.Unlock()
}

func (s *workspaceSync) seedHistory(cursors map[string]sessions.HistoryCursor) {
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
	s := &workspaceSync{source: c.Source, deviceID: deviceID, adapters: c.HistoryAdapters, readIncremental: c.ReadIncremental, decodeIncremental: c.DecodeIncremental, redactText: c.RedactText, cursors: map[string]historyCursor{}}
	if c.Executor != nil {
		s.runClaim = c.Executor.Claim
	}
	return s
}

// sendHistory tails complete JSONL records, redacts decoded copies and waits
// for the Hub's durable acknowledgement before moving each local cursor.
func (s *workspaceSync) sendHistory(ctx context.Context, conn Control, acks <-chan historyAck) error {
	if s.source == nil {
		return nil
	}
	items, _, err := s.source.Snapshot(ctx, s.deviceID)
	if err != nil {
		return err
	}
	for _, item := range items {
		if s.runClaim != nil {
			claim, bound := s.runClaim(item.Key)
			if bound && claim == nil {
				continue
			}
		}
		adapter, ok := s.adapters[item.Agent]
		if !ok || item.File == "" {
			continue
		}
		s.mu.Lock()
		cursor := s.cursors[item.Key]
		s.mu.Unlock()
		if s.readIncremental == nil || s.decodeIncremental == nil {
			continue
		}
		read, err := s.readIncremental(item.File, cursor.offset)
		if err != nil {
			continue
		}
		reset := read.Reset || (cursor.head != "" && read.FileHeadHash != cursor.head)
		if reset {
			read, err = s.readIncremental(item.File, 0)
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
		// A complete batch may contain only native records that this adapter
		// intentionally ignores. It still has to be acknowledged so the byte
		// cursor advances past those records.
		if len(read.Lines) == 0 && read.NextOffset == cursor.offset {
			continue
		}
		if err := s.sendHistoryLines(ctx, conn, acks, item, adapter, read, cursor, reset); err != nil {
			return err
		}
	}
	return nil
}

// sendHistoryLines turns complete source lines into protocol-sized frames.
// A frame only advances the durable cursor after all messages from a source
// line have been sent. If a decoded line expands into several frames, the
// intermediate frames keep the line-start offset so a reconnect safely
// retries the line and lets the Hub deduplicate messages by line and index.
func (s *workspaceSync) sendHistoryLines(ctx context.Context, conn Control, acks <-chan historyAck, item sessions.Session, adapter sessions.TranscriptAdapter, read IncrementalRead, cursor historyCursor, reset bool) error {
	messages := []sessions.SyncedMessage{}
	warnings := []sessions.WarningDetail{}
	batchEnd := cursor.offset
	batchRecords := cursor.records
	batchLines := int64(0)
	batchReset := reset
	warningIndex := 0

	send := func(payloadMessages []sessions.SyncedMessage, payloadWarnings []sessions.WarningDetail, endOffset, syncedRecords int64, frameReset bool) error {
		frame := devices.Presence{
			Type: "history_batch", SessionKey: item.Key, RepoKey: item.RepoKey,
			FileHeadHash: read.FileHeadHash, StartOffset: cursor.offset,
			EndOffset: endOffset, SyncedRecords: syncedRecords, Reset: frameReset,
			Messages: payloadMessages, Warnings: payloadWarnings,
		}
		if s.runClaim != nil {
			frame.RunClaim, _ = s.runClaim(item.Key)
		}
		if _, err := json.Marshal(frame); err != nil {
			return err
		}
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := conn.Send(writeCtx, devices.Presence(frame))
		cancel()
		if err != nil {
			return err
		}
		ack, err := waitHistoryAck(ctx, acks, item.Key)
		if err != nil {
			return err
		}
		cursor = historyCursor{offset: ack.offset, head: read.FileHeadHash, records: ack.records}
		s.mu.Lock()
		s.cursors[item.Key] = cursor
		s.mu.Unlock()
		return nil
	}

	flush := func() error {
		if batchLines == 0 && len(messages) == 0 && len(warnings) == 0 {
			return nil
		}
		if err := send(messages, warnings, batchEnd, batchRecords, batchReset); err != nil {
			return err
		}
		messages = nil
		warnings = nil
		batchLines = 0
		batchRecords = cursor.records
		batchEnd = cursor.offset
		batchReset = false
		return nil
	}

	for _, line := range read.Lines {
		lineMessages, lineWarnings := s.decodeIncremental(adapter, []IncrementalLine{line})
		if bytes.Equal(line.Data, []byte(`{"oversized":true}`)) && warningIndex < len(read.Warnings) {
			lineWarnings = append(lineWarnings, read.Warnings[warningIndex])
			warningIndex++
		}
		lineMessages, lineWarnings = fitHistoryPayload(lineMessages, lineWarnings)

		if historyPayloadFits(append(append([]sessions.SyncedMessage{}, messages...), lineMessages...), append(append([]sessions.WarningDetail{}, warnings...), lineWarnings...)) {
			messages = append(messages, lineMessages...)
			warnings = append(warnings, lineWarnings...)
			batchEnd = line.EndOffset
			batchRecords++
			batchLines++
			continue
		}
		if err := flush(); err != nil {
			return err
		}

		// Most lines fit on their own. A decoded record can nevertheless expand
		// into more than one message, so send its payload in safe chunks while
		// advancing the cursor only on the final chunk.
		if historyPayloadFits(lineMessages, lineWarnings) {
			messages = append(messages, lineMessages...)
			warnings = append(warnings, lineWarnings...)
			batchEnd = line.EndOffset
			batchRecords++
			batchLines++
			continue
		}
		if err := sendHistoryLineChunks(send, lineMessages, lineWarnings, line.Offset, line.EndOffset, cursor.records+1, batchReset); err != nil {
			return err
		}
		batchRecords = cursor.records
		batchEnd = cursor.offset
		batchReset = false
	}
	return flush()
}

func sendHistoryLineChunks(send func([]sessions.SyncedMessage, []sessions.WarningDetail, int64, int64, bool) error, messages []sessions.SyncedMessage, warnings []sessions.WarningDetail, lineStart, lineEnd, lineRecords int64, reset bool) error {
	chunks := []struct {
		messages []sessions.SyncedMessage
		warnings []sessions.WarningDetail
	}{}
	current := struct {
		messages []sessions.SyncedMessage
		warnings []sessions.WarningDetail
	}{}
	flush := func() {
		if len(current.messages) == 0 && len(current.warnings) == 0 {
			return
		}
		chunks = append(chunks, current)
		current = struct {
			messages []sessions.SyncedMessage
			warnings []sessions.WarningDetail
		}{}
	}
	addMessage := func(message sessions.SyncedMessage) {
		candidate := append(append([]sessions.SyncedMessage{}, current.messages...), message)
		if !historyPayloadFits(candidate, current.warnings) {
			flush()
		}
		current.messages = append(current.messages, message)
	}
	addWarning := func(warning sessions.WarningDetail) {
		candidate := append(append([]sessions.WarningDetail{}, current.warnings...), warning)
		if !historyPayloadFits(current.messages, candidate) {
			flush()
		}
		current.warnings = append(current.warnings, warning)
	}
	for i := range messages {
		addMessage(messages[i])
	}
	for i := range warnings {
		addWarning(warnings[i])
	}
	flush()
	for i, chunk := range chunks {
		endOffset, records := lineStart, lineRecords-1
		if i == len(chunks)-1 {
			endOffset, records = lineEnd, lineRecords
		}
		if err := send(chunk.messages, chunk.warnings, endOffset, records, reset && i == 0); err != nil {
			return err
		}
	}
	return nil
}

func historyPayloadFits(messages []sessions.SyncedMessage, warnings []sessions.WarningDetail) bool {
	if len(messages) > sessions.MaxHistoryBatchMessages || len(warnings) > sessions.MaxHistoryWarningCount {
		return false
	}
	textBytes := 0
	for _, message := range messages {
		payload, err := json.Marshal(message)
		if err != nil || len(payload) > sessions.MaxHistoryBodyBytes || textBytes > sessions.MaxHistoryBodyBytes-len(payload) {
			return false
		}
		textBytes += len(payload)
	}
	warningBytes := 0
	for _, warning := range warnings {
		size := len(warning.Kind) + len(warning.Message)
		if size > sessions.MaxHistoryWarningBytes || warningBytes > sessions.MaxHistoryWarningBytes-size {
			return false
		}
		warningBytes += size
	}
	return true
}

func fitHistoryPayload(messages []sessions.SyncedMessage, warnings []sessions.WarningDetail) ([]sessions.SyncedMessage, []sessions.WarningDetail) {
	for i := range messages {
		payload, err := json.Marshal(messages[i])
		if err != nil || len(payload) > sessions.MaxHistoryBodyBytes {
			messages[i].Role = "tool"
			messages[i].Kind = "oversized"
			messages[i].Text = "[超大记录已省略]"
			messages[i].Meta = nil
		}
	}
	for i := range warnings {
		if len(warnings[i].Kind)+len(warnings[i].Message) > sessions.MaxHistoryWarningBytes {
			warnings[i].Message = "历史警告正文超过上限，已省略"
		}
	}
	return messages, warnings
}

func waitHistoryAck(ctx context.Context, acks <-chan historyAck, key string) (historyAck, error) {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case ack := <-acks:
			if ack.err != nil {
				return historyAck{}, ack.err
			}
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

func (s *workspaceSync) send(ctx context.Context, conn Control, force bool) error {
	items, workspaces := []sessions.Session{}, []sessions.RepoWorkspace{}
	if s.source != nil {
		var err error
		items, workspaces, err = s.source.Snapshot(ctx, s.deviceID)
		if err != nil {
			return err
		}
	}
	for i := range items {
		if s.redactText != nil {
			items[i].Title = s.redactText(items[i].Title)
		}
	}
	// Observation times do not make an otherwise unchanged snapshot different.
	for i := range workspaces {
		workspaces[i].UpdatedAt = time.Time{}
	}
	frame := devices.Presence{Type: "workspaces", Sessions: items, Workspaces: workspaces}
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
	if err := conn.Send(writeCtx, devices.Presence(frame)); err != nil {
		return err
	}
	s.digest = digest
	return nil
}
