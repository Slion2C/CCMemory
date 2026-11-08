package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"agentrepo/internal/handoff"
)

func handoffEvent(id, handoffID string, action handoff.EventAction, from, to handoff.Status) handoff.Event {
	return handoff.Event{
		ID:         id,
		HandoffID:  handoffID,
		Action:     action,
		ActorID:    "admin-1",
		DeviceID:   "dev-admin",
		FromStatus: from,
		ToStatus:   to,
		CreatedAt:  time.Date(2026, 11, 8, 9, 5, 0, 0, time.UTC),
	}
}

func countHandoffEvents(t *testing.T, s *Store, handoffID string) int {
	t.Helper()
	var n int
	if err := s.read.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM handoff_events WHERE handoff_id=?`, handoffID).Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

func TestCreateHandoffWithEventCommitsRecordAndAudit(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-source")

	record := handoffRecord("lin-source")
	record.RequestID = "req-1"
	event := handoffEvent("ev-1", record.ID, handoff.EventCreated, "", handoff.StatusRequested)
	if err := s.CreateHandoffWithEvent(ctx, record, event); err != nil {
		t.Fatalf("create with event: %v", err)
	}

	got, err := s.Handoff(ctx, record.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.RequestID != "req-1" {
		t.Fatalf("request id = %q", got.RequestID)
	}
	byRequest, ok, err := s.HandoffByRequest(ctx, "req-1")
	if err != nil || !ok || byRequest.ID != record.ID {
		t.Fatalf("by request = %+v, %v, %v", byRequest, ok, err)
	}
	if n := countHandoffEvents(t, s, record.ID); n != 1 {
		t.Fatalf("events = %d, want 1", n)
	}
}

func TestCreateHandoffWithEventRollsBackWhenAuditFails(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-a")
	insertLineageRow(t, s, "lin-b")

	first := handoffRecord("lin-a")
	if err := s.CreateHandoffWithEvent(ctx, first, handoffEvent("ev-dup", first.ID, handoff.EventCreated, "", handoff.StatusRequested)); err != nil {
		t.Fatalf("create first: %v", err)
	}

	second := handoffRecord("lin-b")
	second.ID = "ho-second"
	// Reusing the event primary key makes the audit insert fail after the
	// handoff insert. Both must roll back.
	if err := s.CreateHandoffWithEvent(ctx, second, handoffEvent("ev-dup", second.ID, handoff.EventCreated, "", handoff.StatusRequested)); err == nil {
		t.Fatal("duplicate event id accepted")
	}
	if _, err := s.Handoff(ctx, second.ID); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("failed create left a record: %v", err)
	}
	if n := countHandoffEvents(t, s, first.ID); n != 1 {
		t.Fatalf("first events = %d, want 1", n)
	}
}

func TestUpdateHandoffWithEventGuardsExpectedStatus(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-source")

	record := handoffRecord("lin-source")
	if err := s.CreateHandoffWithEvent(ctx, record, handoffEvent("ev-create", record.ID, handoff.EventCreated, "", handoff.StatusRequested)); err != nil {
		t.Fatalf("create: %v", err)
	}

	next, _, err := handoff.DecideCancelled(record, record.UpdatedAt.Add(time.Minute))
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	cancelEvent := handoffEvent("ev-cancel", record.ID, handoff.EventCancelled, record.Status, next.Status)
	cancelEvent.FailureCode = next.FailureCode
	cancelEvent.SummarySHA256 = next.SummarySHA256
	if err := s.UpdateHandoffWithEvent(ctx, next, record.Status, cancelEvent); err != nil {
		t.Fatalf("update with event: %v", err)
	}
	got, err := s.Handoff(ctx, record.ID)
	if err != nil || got.Status != handoff.StatusCancelled {
		t.Fatalf("cancelled record = %+v, %v", got, err)
	}
	if n := countHandoffEvents(t, s, record.ID); n != 2 {
		t.Fatalf("events = %d, want 2", n)
	}

	// A second writer that still expects requested must lose and write nothing.
	stale := handoffEvent("ev-stale", record.ID, handoff.EventCancelled, record.Status, next.Status)
	if err := s.UpdateHandoffWithEvent(ctx, next, record.Status, stale); !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("stale update err = %v", err)
	}
	if n := countHandoffEvents(t, s, record.ID); n != 2 {
		t.Fatalf("stale update wrote an event: %d", n)
	}
	if err := s.UpdateHandoffWithEvent(ctx, next, handoff.StatusRequested, stale); !errors.Is(err, handoff.ErrConflict) && !errors.Is(err, handoff.ErrNotFound) {
		// Reaching the guard means the record moved; a missing record is also a
		// legitimate stale outcome for a deleted lineage.
		t.Fatalf("missing-status update err = %v", err)
	}
}

func TestHandoffByRequestReturnsNotFoundForEmptyOrUnknown(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if _, ok, err := s.HandoffByRequest(ctx, ""); err != nil || ok {
		t.Fatalf("empty request = %v, %v", ok, err)
	}
	if _, ok, err := s.HandoffByRequest(ctx, "missing"); err != nil || ok {
		t.Fatalf("unknown request = %v, %v", ok, err)
	}
}

func TestHandoffRequestIDIsUnique(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-a")
	insertLineageRow(t, s, "lin-b")

	first := handoffRecord("lin-a")
	first.RequestID = "same-request"
	if err := s.CreateHandoff(ctx, first); err != nil {
		t.Fatalf("create first: %v", err)
	}
	second := handoffRecord("lin-b")
	second.ID = "ho-second"
	second.RequestID = "same-request"
	if err := s.CreateHandoff(ctx, second); err == nil {
		t.Fatal("duplicate request id accepted")
	}
}

func TestHandoffEventActionsAreSeededAndEnforced(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	var actions int
	if err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM handoff_event_actions`).Scan(&actions); err != nil {
		t.Fatalf("read action lookup: %v", err)
	}
	if actions != 9 {
		t.Fatalf("seeded actions = %d, want 9", actions)
	}
	if _, err := s.write.ExecContext(ctx,
		`INSERT INTO handoff_events(id, handoff_id, action, created_at) VALUES ('ev-unknown','ho-unknown','unknown_action',?)`,
		stamp(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC))); err == nil {
		t.Fatal("unknown handoff event action was accepted")
	}
}
