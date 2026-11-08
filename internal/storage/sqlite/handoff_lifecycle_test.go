package sqlite

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"agentrepo/internal/handoff"
	"agentrepo/internal/sessions/lineage"
)

const lifecycleSummary = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func putLifecycleState(t *testing.T, s *Store, id string) {
	t.Helper()
	if err := s.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		return tx.PutState(lineage.State{ID: id, Title: id, Agent: "claude"})
	}); err != nil {
		t.Fatalf("put state %s: %v", id, err)
	}
}

func lifecycleHandoff(source, target string) handoff.Record {
	record := handoffRecord(source)
	record.Status = handoff.StatusSummaryReady
	record.CutID = "cut-1"
	record.SourceHead = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	record.TargetLineageID = target
	record.SummarySHA256 = lifecycleSummary
	record.SummaryBytes = 128
	record.SkillVersion = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	record.RedactionRuleVersion = "redact-v1"
	return record
}

func deleteLineageWithCleanup(t *testing.T, s *Store, id string, cleaned *[]string) error {
	t.Helper()
	service := lineage.New(s, lineage.Options{
		Now: func() time.Time { return time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC) },
		SummaryCleanup: func(_ context.Context, digests []string) error {
			*cleaned = append(*cleaned, digests...)
			return nil
		},
	})
	return service.DeleteSession(context.Background(), lineage.Caller{Principal: "admin", Admin: true}, id)
}

func TestDeleteSourceLineageCascadesHandoffAndCleansSummary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	putLifecycleState(t, s, "lin-source")
	putLifecycleState(t, s, "lin-target")

	record := lifecycleHandoff("lin-source", "lin-target")
	event := handoffEvent("ev-lifecycle", record.ID, handoff.EventConfirmed, handoff.StatusSummaryReady, handoff.StatusTargetCreating)
	if err := s.CreateHandoffWithEvent(ctx, record, event); err != nil {
		t.Fatalf("create handoff: %v", err)
	}

	var cleaned []string
	if err := deleteLineageWithCleanup(t, s, "lin-source", &cleaned); err != nil {
		t.Fatalf("delete source: %v", err)
	}
	if !slices.Equal(cleaned, []string{lifecycleSummary}) {
		t.Fatalf("cleaned = %v", cleaned)
	}
	if _, err := s.Handoff(ctx, record.ID); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("handoff survived cascade: %v", err)
	}
	events, err := s.HandoffEvents(ctx, record.ID)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].ID != "ev-lifecycle" {
		t.Fatalf("audit events were not retained: %+v", events)
	}
}

func TestDeleteTargetLineageCascadesHandoffAndCleansSummary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	putLifecycleState(t, s, "lin-source")
	putLifecycleState(t, s, "lin-target")

	record := lifecycleHandoff("lin-source", "lin-target")
	if err := s.CreateHandoffWithEvent(ctx, record,
		handoffEvent("ev-target", record.ID, handoff.EventConfirmed, handoff.StatusSummaryReady, handoff.StatusTargetCreating)); err != nil {
		t.Fatalf("create handoff: %v", err)
	}

	var cleaned []string
	if err := deleteLineageWithCleanup(t, s, "lin-target", &cleaned); err != nil {
		t.Fatalf("delete target: %v", err)
	}
	if !slices.Equal(cleaned, []string{lifecycleSummary}) {
		t.Fatalf("cleaned = %v", cleaned)
	}
	if _, err := s.Handoff(ctx, record.ID); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("handoff survived cascade: %v", err)
	}
}

func TestConcurrentActiveHandoffsForSameSourceConflict(t *testing.T) {
	s := openTestStore(t)
	insertLineageRow(t, s, "lin-source")

	records := []handoff.Record{handoffRecord("lin-source"), handoffRecord("lin-source")}
	records[1].ID = "ho-second"
	errs := make(chan error, len(records))
	start := make(chan struct{})
	for _, record := range records {
		record := record
		go func() {
			<-start
			errs <- s.CreateHandoff(context.Background(), record)
		}()
	}
	close(start)

	var created, conflicted int
	for range records {
		err := <-errs
		switch {
		case err == nil:
			created++
		case errors.Is(err, handoff.ErrActiveConflict):
			conflicted++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if created != 1 || conflicted != 1 {
		t.Fatalf("created=%d conflicted=%d", created, conflicted)
	}
	active, ok, err := s.ActiveHandoff(context.Background(), "lin-source")
	if err != nil || !ok || !active.Status.Active() {
		t.Fatalf("active = %+v, %v, %v", active, ok, err)
	}
}

func TestHandoffSummaryReferencedBySourceOrTarget(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	putLifecycleState(t, s, "lin-source")
	putLifecycleState(t, s, "lin-target")

	record := lifecycleHandoff("lin-source", "lin-target")
	if err := s.CreateHandoff(ctx, record); err != nil {
		t.Fatalf("create: %v", err)
	}
	referenced, err := s.HandoffSummaryReferenced(ctx, lifecycleSummary)
	if err != nil || !referenced {
		t.Fatalf("referenced = %v, %v", referenced, err)
	}
	if referenced, err := s.HandoffSummaryReferenced(ctx, "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"); err != nil || referenced {
		t.Fatalf("unknown digest referenced = %v, %v", referenced, err)
	}
	if _, err := s.write.ExecContext(ctx, `DELETE FROM handoffs WHERE id = ?`, record.ID); err != nil {
		t.Fatal(err)
	}
	if referenced, err := s.HandoffSummaryReferenced(ctx, lifecycleSummary); err != nil || referenced {
		t.Fatalf("digest after delete = %v, %v", referenced, err)
	}
}

func TestDeleteLineageWithoutSummariesCallsNoCleanup(t *testing.T) {
	s := openTestStore(t)
	putLifecycleState(t, s, "lin-source")
	called := false
	service := lineage.New(s, lineage.Options{
		SummaryCleanup: func(context.Context, []string) error {
			called = true
			return nil
		},
	})
	if err := service.DeleteSession(context.Background(), lineage.Caller{Principal: "admin", Admin: true}, "lin-source"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if called {
		t.Fatal("cleanup called without summary digests")
	}
}
