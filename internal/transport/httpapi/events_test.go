package httpapi

import (
	"testing"

	"agentrepo/internal/sessions"
)

func TestEmitEventDeduplicatesSequenceAfterGapRepair(t *testing.T) {
	after := int64(10)
	var written []int64
	write := func(event sessions.HubEvent) bool {
		written = append(written, event.Seq)
		return true
	}
	if !emitEvent(after, sessions.HubEvent{Seq: 11}, write, &after) {
		t.Fatal("first event was rejected")
	}
	if after != 11 || len(written) != 1 || written[0] != 11 {
		t.Fatalf("first event = after %d written %v", after, written)
	}
	if !emitEvent(after, sessions.HubEvent{Seq: 11}, write, &after) {
		t.Fatal("duplicate event was treated as a write failure")
	}
	if !emitEvent(after, sessions.HubEvent{Seq: 10}, write, &after) {
		t.Fatal("older event was treated as a write failure")
	}
	if len(written) != 1 {
		t.Fatalf("duplicate sequence was written: %v", written)
	}
}
