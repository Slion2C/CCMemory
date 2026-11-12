package runner

import (
	"encoding/json"
	"strings"
	"testing"

	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
)

func TestCanonicalHistoryBudgetsIncludeMetadata(t *testing.T) {
	message := sessions.SyncedMessage{Role: "tool", Kind: "message", Text: "short", Meta: &sessions.StructuredMeta{Kind: sessions.BlockToolCall, Summary: strings.Repeat("m", 300<<10)}}
	if !historyPayloadFits([]sessions.SyncedMessage{message}, nil) {
		t.Fatal("one bounded card should fit")
	}
	messages := []sessions.SyncedMessage{message, message}
	if historyPayloadFits(messages, nil) {
		t.Fatal("sender ignored metadata batch bytes")
	}
	if err := devices.ValidateHistoryBatch(devices.Presence{Messages: messages}); err == nil {
		t.Fatal("receiver ignored metadata batch bytes")
	}
	calls := 0
	err := sendHistoryLineChunks(func(ms []sessions.SyncedMessage, ws []sessions.WarningDetail, end, records int64, reset bool) error {
		calls++
		if len(ms) != 1 {
			t.Fatalf("expected separate batches, got %d", len(ms))
		}
		if err := devices.ValidateHistoryBatch(devices.Presence{Messages: ms, Warnings: ws}); err != nil {
			t.Fatalf("sender/receiver disagree: %v", err)
		}
		return nil
	}, messages, nil, 0, 100, 1, false)
	if err != nil || calls != 2 {
		t.Fatalf("chunking: calls=%d err=%v", calls, err)
	}
}

func TestCanonicalHistoryOversizedMetadataUsesPlaceholder(t *testing.T) {
	message := sessions.SyncedMessage{LineOffset: 12, LineEndOffset: 100, MsgIndex: 2, Role: "tool", Text: "small", Meta: &sessions.StructuredMeta{Kind: sessions.BlockToolCall, Summary: strings.Repeat("m", sessions.MaxHistoryBodyBytes)}}
	if historyPayloadFits([]sessions.SyncedMessage{message}, nil) {
		t.Fatal("sender accepted oversized meta")
	}
	if err := devices.ValidateHistoryBatch(devices.Presence{Messages: []sessions.SyncedMessage{message}}); err == nil {
		t.Fatal("receiver accepted oversized meta")
	}
	out, _ := fitHistoryPayload([]sessions.SyncedMessage{message}, nil)
	if out[0].Meta != nil || out[0].Kind != "oversized" || out[0].LineOffset != 12 || out[0].MsgIndex != 2 {
		t.Fatalf("invalid omission: %+v", out[0])
	}
	if !historyPayloadFits(out, nil) {
		t.Fatal("placeholder does not fit")
	}
	if err := devices.ValidateHistoryBatch(devices.Presence{Messages: out}); err != nil {
		t.Fatal(err)
	}
}

func TestCanonicalHistoryBudgetCountsJSONEscaping(t *testing.T) {
	message := sessions.SyncedMessage{Role: "tool", Text: "x", Meta: &sessions.StructuredMeta{Kind: sessions.BlockToolCall, Summary: strings.Repeat("<", 100<<10)}}
	raw, _ := json.Marshal(message)
	if len(raw) <= sessions.MaxHistoryBodyBytes {
		t.Fatal("fixture must exceed escaped wire budget")
	}
	if historyPayloadFits([]sessions.SyncedMessage{message}, nil) {
		t.Fatal("sender counted unescaped metadata")
	}
	if err := devices.ValidateHistoryBatch(devices.Presence{Messages: []sessions.SyncedMessage{message}}); err == nil {
		t.Fatal("receiver counted unescaped metadata")
	}
}
