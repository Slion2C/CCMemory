package sqlite

import (
	"context"
	"testing"
	"time"

	"agentrepo/internal/handoff"
)

const testHead = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestAssignedHandoffsFiltersByDeviceAndActiveStatus(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-source")

	source := handoffRecord("lin-source")
	source.ID = "ho-source"
	source.Status = handoff.StatusPreflighting
	source.SourceDeviceID = "dev-source"
	source.TargetDeviceID = "dev-target"
	source.CreatedAt = source.CreatedAt.Add(-time.Hour)
	source.UpdatedAt = source.CreatedAt
	if err := s.CreateHandoff(ctx, source); err != nil {
		t.Fatalf("create source: %v", err)
	}

	insertLineageRow(t, s, "lin-second")
	second := handoffRecord("lin-second")
	second.ID = "ho-second"
	second.Status = handoff.StatusRequested
	second.SourceDeviceID = "dev-other"
	second.TargetDeviceID = "dev-target"
	if err := s.CreateHandoff(ctx, second); err != nil {
		t.Fatalf("create second: %v", err)
	}

	insertLineageRow(t, s, "lin-done")
	done := handoffRecord("lin-done")
	done.ID = "ho-done"
	done.Status = handoff.StatusReady
	done.ReadyAt = time.Now().UTC()
	done.SourceDeviceID = "dev-source"
	done.TargetDeviceID = "dev-target"
	if err := s.CreateHandoff(ctx, done); err != nil {
		t.Fatalf("create done: %v", err)
	}

	got, err := s.AssignedHandoffs(ctx, "dev-target")
	if err != nil {
		t.Fatalf("assigned: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("assigned = %+v", got)
	}
	if got[0].ID != "ho-source" || got[1].ID != "ho-second" {
		t.Fatalf("order = %s, %s", got[0].ID, got[1].ID)
	}

	got, err = s.AssignedHandoffs(ctx, "dev-source")
	if err != nil {
		t.Fatalf("assigned source: %v", err)
	}
	if len(got) != 1 || got[0].ID != "ho-source" {
		t.Fatalf("source assigned = %+v", got)
	}

	got, err = s.AssignedHandoffs(ctx, "dev-missing")
	if err != nil || len(got) != 0 {
		t.Fatalf("missing device = %+v, %v", got, err)
	}
}

func TestHandoffEventsAcceptDeviceReports(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-source")

	record := handoffRecord("lin-source")
	if err := s.CreateHandoffWithEvent(ctx, record, handoffEvent("ev-create", record.ID, handoff.EventCreated, "", handoff.StatusRequested)); err != nil {
		t.Fatalf("create: %v", err)
	}
	next, _, err := handoff.DecideStartPreflight(record, record.UpdatedAt.Add(time.Minute))
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	next.SourcePreflight = handoff.PreflightPassed
	next.TargetPreflight = handoff.PreflightPassed
	event := handoffEvent("ev-preflight", record.ID, handoff.EventPreflightReport, record.Status, next.Status)
	event.DeviceID = "dev-source"
	event.ActorID = "device:dev-source:source"
	if err := s.UpdateHandoffWithEvent(ctx, next, record.Status, event); err != nil {
		t.Fatalf("preflight event: %v", err)
	}

	beforeStop := next.Status
	next, _, err = handoff.DecidePreflightPassed(next, next.UpdatedAt.Add(time.Minute))
	if err != nil {
		t.Fatalf("decide preflight passed: %v", err)
	}
	passedEvent := handoffEvent("ev-preflight-passed", record.ID, handoff.EventPreflightReport, beforeStop, next.Status)
	passedEvent.DeviceID = "dev-source"
	if err := s.UpdateHandoffWithEvent(ctx, next, beforeStop, passedEvent); err != nil {
		t.Fatalf("preflight passed event: %v", err)
	}
	stopped, _, err := handoff.DecideStopped(next, handoff.SourceCut{
		CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "claude-v1",
	}, next.UpdatedAt.Add(time.Minute))
	if err != nil {
		t.Fatalf("decide stopped: %v", err)
	}
	stopEvent := handoffEvent("ev-stop", record.ID, handoff.EventStopReport, next.Status, stopped.Status)
	stopEvent.DeviceID = "dev-source"
	if err := s.UpdateHandoffWithEvent(ctx, stopped, next.Status, stopEvent); err != nil {
		t.Fatalf("stop event: %v", err)
	}
	events, err := s.HandoffEvents(ctx, record.ID)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 4 || events[3].Action != handoff.EventStopReport {
		t.Fatalf("events = %+v", events)
	}
	if events[3].ToStatus != handoff.StatusSummarizing {
		t.Fatalf("stop event to = %q", events[3].ToStatus)
	}
}
