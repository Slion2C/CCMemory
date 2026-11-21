package handoffhub_test

import (
	"context"
	"errors"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
)

type fakeTargets struct {
	calls []string
	err   error
}

func (f *fakeTargets) CreateHandoffTarget(_ context.Context, _ handoff.Caller, source, target, targetAgent, head string) error {
	f.calls = append(f.calls, source+">"+target+":"+targetAgent+"@"+head)
	return f.err
}

func summaryReadyRecord() handoff.Record {
	record := deviceRecord(handoff.StatusSummaryReady)
	record.SourceTitle = "实现交接"
	record.SourceHead = testHead
	record.CutID = "cut-1"
	record.SummarySHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	record.SummaryBytes = 100
	record.SkillVersion = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	record.RedactionRuleVersion = "redact-v1"
	return record
}

func newConfirmService(t *testing.T, record handoff.Record, targets *fakeTargets) (*handoffhub.Service, *fakeRepo) {
	t.Helper()
	repo := newFakeRepo()
	repo.records[record.ID] = record
	service := handoffhub.New(repo, nil, handoffhub.Options{
		Agents:  testHubAgents{},
		Targets: targets,
	})
	return service, repo
}

func TestConfirmCreatesTargetLineageAndMovesToTargetCreating(t *testing.T) {
	record := summaryReadyRecord()
	targets := &fakeTargets{}
	service, repo := newConfirmService(t, record, targets)

	got, err := service.Confirm(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if got.Status != handoff.StatusTargetCreating || got.TargetLineageID != "lin-"+record.ID {
		t.Fatalf("record = %+v", got)
	}
	if len(targets.calls) != 1 || targets.calls[0] != "lin-source>lin-"+record.ID+":"+record.TargetAgent+"@"+testHead {
		t.Fatalf("target calls = %+v", targets.calls)
	}
	if len(repo.events) != 1 || repo.events[0].Action != handoff.EventConfirmed ||
		repo.events[0].FromStatus != handoff.StatusSummaryReady ||
		repo.events[0].ToStatus != handoff.StatusTargetCreating ||
		repo.events[0].ActorID != "admin-1" {
		t.Fatalf("events = %+v", repo.events)
	}

	// A repeated confirm returns the same target lineage and writes no event.
	repeat, err := service.Confirm(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("repeat confirm: %v", err)
	}
	if repeat.TargetLineageID != got.TargetLineageID || repeat.Status != handoff.StatusTargetCreating {
		t.Fatalf("repeat = %+v", repeat)
	}
	if len(targets.calls) != 1 || len(repo.events) != 1 {
		t.Fatalf("repeat created work: calls=%d events=%d", len(targets.calls), len(repo.events))
	}
}

func TestConfirmRequiresAdminAndSummaryReady(t *testing.T) {
	record := summaryReadyRecord()
	targets := &fakeTargets{}
	service, repo := newConfirmService(t, record, targets)
	if _, err := service.Confirm(context.Background(), handoff.Caller{Principal: "user"}, record.ID); !errors.Is(err, handoff.ErrForbidden) {
		t.Fatalf("non-admin err = %v", err)
	}
	if len(targets.calls) != 0 || len(repo.events) != 0 {
		t.Fatal("non-admin performed work")
	}

	requested := deviceRecord(handoff.StatusRequested)
	repo.records[requested.ID] = requested
	if _, err := service.Confirm(context.Background(), admin, requested.ID); !errors.Is(err, handoff.ErrInvalidTransition) {
		t.Fatalf("wrong status err = %v", err)
	}
	if len(targets.calls) != 0 {
		t.Fatal("wrong status created a target lineage")
	}
}

func TestConfirmPropagatesTargetLineageConflict(t *testing.T) {
	record := summaryReadyRecord()
	targets := &fakeTargets{err: handoff.ErrConflict}
	service, repo := newConfirmService(t, record, targets)
	if _, err := service.Confirm(context.Background(), admin, record.ID); !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	if repo.records[record.ID].Status != handoff.StatusSummaryReady || len(repo.events) != 0 {
		t.Fatalf("failed confirm changed record: %+v", repo.records[record.ID])
	}
}

func TestConfirmReturnsExistingReadyRecord(t *testing.T) {
	record := summaryReadyRecord()
	record.Status = handoff.StatusReady
	record.TargetLineageID = "lin-target"
	targets := &fakeTargets{}
	service, repo := newConfirmService(t, record, targets)
	got, err := service.Confirm(context.Background(), admin, record.ID)
	if err != nil || got.Status != handoff.StatusReady {
		t.Fatalf("confirm = %+v, %v", got, err)
	}
	if len(targets.calls) != 0 || len(repo.events) != 0 {
		t.Fatalf("ready confirm did work: calls=%d events=%d", len(targets.calls), len(repo.events))
	}
}
