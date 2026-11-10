package handoffhub_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
)

// auditServices wires the administrator and device services to one shared
// repository so every transition's record and audit event land together.
func auditServices(t *testing.T, cas handoff.SummaryCAS, binder *fakeBinder) (*handoffhub.Service, *handoffhub.DeviceService, *fakeRepo) {
	t.Helper()
	repo := newFakeRepo()
	sources := &fakeSources{sources: map[string]handoff.Source{
		"lin-source": {LineageID: "lin-source", Title: "源会话", Agent: "claude", DeviceID: "dev-source", CWD: "/work/repo"},
	}}
	next := 0
	newID := func(prefix string) string {
		next++
		return fmt.Sprintf("%s%d", prefix, next)
	}
	admin := handoffhub.New(repo, sources, handoffhub.Options{
		Agents:    testHubAgents{},
		Now:       func() time.Time { return testNow },
		NewID:     newID,
		Summaries: cas,
		Targets:   &fakeTargets{},
	})
	device := handoffhub.NewDevice(repo, handoffhub.Options{
		Now:       func() time.Time { return testNow },
		NewID:     newID,
		Summaries: cas,
		Binder:    binder,
		Redactor:  testRedactor{},
	})
	return admin, device, repo
}

// assertTransitionEvents checks that every event names its previous and next
// state, and that no transition is missing from the trail.
func assertTransitionEvents(t *testing.T, events []handoff.Event, wantActions []handoff.EventAction, wantTos []handoff.Status) {
	t.Helper()
	if len(events) != len(wantActions) {
		t.Fatalf("events = %d, want %d: %+v", len(events), len(wantActions), events)
	}
	for i, event := range events {
		if event.Action != wantActions[i] {
			t.Fatalf("event[%d] action = %q, want %q", i, event.Action, wantActions[i])
		}
		if event.ToStatus != wantTos[i] {
			t.Fatalf("event[%d] to = %q, want %q", i, event.ToStatus, wantTos[i])
		}
		if event.ID == "" || event.HandoffID == "" || event.ActorID == "" ||
			event.DeviceID == "" || event.CreatedAt.IsZero() {
			t.Fatalf("event[%d] lacks audit fields: %+v", i, event)
		}
		if i > 0 && event.FromStatus != events[i-1].ToStatus {
			t.Fatalf("event[%d] from %q does not follow %q", i, event.FromStatus, events[i-1].ToStatus)
		}
	}
}

func TestEveryStageTransitionWritesOneAuditEvent(t *testing.T) {
	cas := newFakeSummaryCAS()
	adminService, deviceService, repo := auditServices(t, cas, &fakeBinder{})
	ctx := context.Background()

	created, err := adminService.Create(ctx, admin, validRequest())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.ID

	sourcePass := handoff.PreflightReport{Role: handoff.RoleSource, Passed: true, RepoKey: "git:repo", Commit: "abc123"}
	if _, err := deviceService.ReportPreflight(ctx, "dev-source", id, sourcePass); err != nil {
		t.Fatalf("source preflight: %v", err)
	}
	if _, err := deviceService.ReportPreflight(ctx, "dev-target", id, handoff.PreflightReport{Role: handoff.RoleTarget, Passed: true}); err != nil {
		t.Fatalf("target preflight: %v", err)
	}
	cut := handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "claude-1"}
	if _, err := deviceService.ReportStop(ctx, "dev-source", id, handoff.StopReport{
		Role: handoff.RoleSource, Passed: true,
		Evidence: handoff.StopEvidence{Supervisor: "runner", InputClosed: true, ActiveProcesses: 0, FinalHistoryHead: testHead},
		Cut:      cut,
	}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	summary := summaryMetadataFor(validSummaryBody)
	if _, err := cas.PutSummary(ctx, []byte(validSummaryBody)); err != nil {
		t.Fatal(err)
	}
	if _, err := deviceService.ReportSummary(ctx, "dev-source", id, handoff.SummaryReport{
		Role: handoff.RoleSource, Passed: true, Summary: summary,
	}); err != nil {
		t.Fatalf("summary: %v", err)
	}
	if _, err := adminService.Regenerate(ctx, admin, id); err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if _, err := deviceService.ReportSummary(ctx, "dev-source", id, handoff.SummaryReport{
		Role: handoff.RoleSource, Passed: true, Summary: summary,
	}); err != nil {
		t.Fatalf("summary after regenerate: %v", err)
	}
	confirmed, err := adminService.Confirm(ctx, admin, id)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}

	injected := handoff.InjectionMessage(confirmed, validSummaryBody)
	lines := targetHistory(injected)
	head, err := handoff.HeadFromLines(lines)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deviceService.ReportTarget(ctx, "dev-target", id, handoff.TargetReport{
		Role: handoff.RoleTarget, Passed: true,
		TargetIdentity: handoff.TargetIdentity{
			ThreadID: "thread-1", NativeKey: "native-1",
			NativePath: "/home/codex/sessions/thread-1.jsonl",
			HomeID:     "/home/codex", FileInstanceID: "instance-1", CWD: "/work/repo",
		},
		InjectedMessage: injected,
		Lines:           lines, Head: head, Recovered: true,
	}); err != nil {
		t.Fatalf("target: %v", err)
	}

	assertTransitionEvents(t, repo.events, []handoff.EventAction{
		handoff.EventCreated,
		handoff.EventPreflightReport,
		handoff.EventPreflightReport,
		handoff.EventStopReport,
		handoff.EventSummaryReport,
		handoff.EventRegenerated,
		handoff.EventSummaryReport,
		handoff.EventConfirmed,
		handoff.EventTargetReport,
	}, []handoff.Status{
		handoff.StatusRequested,
		handoff.StatusPreflighting,
		handoff.StatusStopping,
		handoff.StatusSummarizing,
		handoff.StatusSummaryReady,
		handoff.StatusSummarizing,
		handoff.StatusSummaryReady,
		handoff.StatusTargetCreating,
		handoff.StatusReady,
	})
	if repo.events[4].SummarySHA256 != summary.SHA256 ||
		repo.events[7].SummarySHA256 != summary.SHA256 ||
		repo.events[8].SummarySHA256 != summary.SHA256 {
		t.Fatalf("summary hash missing from summary/confirm/target events: %+v", repo.events)
	}
}

func TestFailureRetryAndCancelTransitionsWriteAuditEvents(t *testing.T) {
	cas := newFakeSummaryCAS()
	adminService, deviceService, repo := auditServices(t, cas, &fakeBinder{})
	ctx := context.Background()

	created, err := adminService.Create(ctx, admin, validRequest())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.ID
	if _, err := deviceService.ReportPreflight(ctx, "dev-source", id, handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: false, Message: "源工作区脏",
	}); err != nil {
		t.Fatalf("failed preflight: %v", err)
	}
	if _, err := adminService.Retry(ctx, admin, id); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, err := adminService.Cancel(ctx, admin, id); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	assertTransitionEvents(t, repo.events, []handoff.EventAction{
		handoff.EventCreated,
		handoff.EventPreflightReport,
		handoff.EventRetried,
		handoff.EventCancelled,
	}, []handoff.Status{
		handoff.StatusRequested,
		handoff.StatusFailed,
		handoff.StatusPreflighting,
		handoff.StatusCancelled,
	})
	if repo.events[1].FailureCode != handoff.FailurePreflightFailed {
		t.Fatalf("failure event missing code: %+v", repo.events[1])
	}
	if repo.events[2].FailureCode != handoff.FailurePreflightFailed {
		t.Fatalf("retry event lost the failure code: %+v", repo.events[2])
	}
}

func TestBindFailureRetryAndReadyWriteAuditEvents(t *testing.T) {
	cas := newFakeSummaryCAS()
	record, body := targetRecord(t)
	digest, err := cas.PutSummary(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	binder := &fakeBinder{failFor: 1}
	adminService, deviceService, repo := auditServices(t, cas, binder)
	ctx := context.Background()

	record.ID = "ho-bind"
	record.SummarySHA256 = digest.SHA256
	record.SummaryBytes = digest.Bytes
	record.SummaryTokensEstimated = handoff.EstimateTokens(digest.Bytes)
	if err := repo.CreateHandoffWithEvent(ctx, record, handoff.Event{
		ID: "hev-create-bind", HandoffID: record.ID, Action: handoff.EventCreated,
		ActorID: "admin-1", DeviceID: "dev-admin", ToStatus: handoff.StatusTargetCreating, CreatedAt: testNow,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	report := passingTargetReport(t, record, body)
	if _, err := deviceService.ReportTarget(ctx, "dev-target", record.ID, report); err != nil {
		t.Fatalf("bind failure should be durable: %v", err)
	}
	if _, err := adminService.Retry(ctx, admin, record.ID); err != nil {
		t.Fatalf("retry: %v", err)
	}
	ready, err := deviceService.ReportTarget(ctx, "dev-target", record.ID, report)
	if err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if ready.Status != handoff.StatusReady {
		t.Fatalf("status = %q", ready.Status)
	}

	assertTransitionEvents(t, repo.events, []handoff.EventAction{
		handoff.EventCreated,
		handoff.EventTargetReport,
		handoff.EventRetried,
		handoff.EventTargetReport,
	}, []handoff.Status{
		handoff.StatusTargetCreating,
		handoff.StatusFailed,
		handoff.StatusTargetCreating,
		handoff.StatusReady,
	})
	if repo.events[1].FailureCode != handoff.FailureTargetBindFailed {
		t.Fatalf("bind failure event missing code: %+v", repo.events[1])
	}
}
