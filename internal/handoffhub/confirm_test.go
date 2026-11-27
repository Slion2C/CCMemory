package handoffhub_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
)

type fakeTargets struct {
	calls      []string
	err        error
	discardErr error
	created    map[string]bool
	discarded  []string
}

func (f *fakeTargets) CreateHandoffTarget(_ context.Context, _ handoff.Caller, source, target, targetAgent, head string) error {
	f.calls = append(f.calls, source+">"+target+":"+targetAgent+"@"+head)
	if f.err != nil {
		return f.err
	}
	if f.created == nil {
		f.created = map[string]bool{}
	}
	f.created[target] = true
	return nil
}

func (f *fakeTargets) DiscardHandoffTarget(_ context.Context, _ handoff.Caller, _ string, target, _ string) error {
	f.discarded = append(f.discarded, target)
	if f.discardErr != nil {
		return f.discardErr
	}
	delete(f.created, target)
	return nil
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

// P1-10: the Hub accepts target CWDs up to 4096 bytes. A >256-byte path used to
// pass creation and fail at binding, so confirm must create the target lineage
// for it too.
func TestConfirmAcceptsLongCwdBeyondIdentityLimit(t *testing.T) {
	record := summaryReadyRecord()
	record.TargetCwd = "/work/" + strings.Repeat("a", 300)
	targets := &fakeTargets{}
	service, _ := newConfirmService(t, record, targets)
	got, err := service.Confirm(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("confirm with 300-byte cwd: %v", err)
	}
	if got.Status != handoff.StatusTargetCreating || len(targets.calls) != 1 {
		t.Fatalf("confirm = %+v calls=%v", got, targets.calls)
	}
}

// P1-10: Confirm applies the same path pre-check as Create and the target
// device, before creating any target lineage that could never be bound.
func TestConfirmRejectsUnbindableCwdBeforeCreatingTarget(t *testing.T) {
	cases := map[string]string{
		"empty":    "",
		"relative": "work/repo",
		"nul":      "/work/\x00repo",
		"too long": "/" + strings.Repeat("a", handoff.MaxHandoffPathBytes),
	}
	for name, cwd := range cases {
		t.Run(name, func(t *testing.T) {
			record := summaryReadyRecord()
			record.TargetCwd = cwd
			targets := &fakeTargets{}
			service, repo := newConfirmService(t, record, targets)
			if _, err := service.Confirm(context.Background(), admin, record.ID); !errors.Is(err, handoff.ErrInvalidRequest) {
				t.Fatalf("err = %v, want ErrInvalidRequest", err)
			}
			if len(targets.calls) != 0 || len(targets.discarded) != 0 {
				t.Fatalf("invalid cwd created/removed target lineage: calls=%v discarded=%v", targets.calls, targets.discarded)
			}
			if repo.records[record.ID].Status != handoff.StatusSummaryReady || len(repo.events) != 0 {
				t.Fatalf("invalid cwd changed the record: %+v events=%d", repo.records[record.ID], len(repo.events))
			}
		})
	}
}

// P1-10: when the target lineage was created but the guarded record update did
// not happen, Confirm compensates by discarding the still-unreferenced lineage.
// The record stays summary_ready, so a retried confirm converges on one lineage
// with no orphan left behind.
func TestConfirmBindingFailureRollsBackTargetAndIsRetryable(t *testing.T) {
	record := summaryReadyRecord()
	targets := &fakeTargets{}
	service, repo := newConfirmService(t, record, targets)
	repo.updateFailures = 1
	if _, err := service.Confirm(context.Background(), admin, record.ID); err == nil {
		t.Fatal("binding failure reported success")
	}
	if len(targets.created) != 0 {
		t.Fatalf("failed confirm left an orphan target lineage: %v", targets.created)
	}
	if len(targets.discarded) != 1 || targets.discarded[0] != "lin-"+record.ID {
		t.Fatalf("rollback calls = %v", targets.discarded)
	}
	if repo.records[record.ID].Status != handoff.StatusSummaryReady {
		t.Fatalf("failed confirm changed record status to %q", repo.records[record.ID].Status)
	}

	repeated, err := service.Confirm(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("retried confirm: %v", err)
	}
	if repeated.Status != handoff.StatusTargetCreating || repeated.TargetLineageID != "lin-"+record.ID {
		t.Fatalf("retried confirm = %+v", repeated)
	}
	if len(targets.created) != 1 || !targets.created["lin-"+record.ID] {
		t.Fatalf("retry did not converge on one target lineage: %v", targets.created)
	}
	if len(repo.events) != 1 || repo.events[0].Action != handoff.EventConfirmed {
		t.Fatalf("retry events = %+v", repo.events)
	}
}
