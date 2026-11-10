package handoffhub_test

import (
	"context"
	"errors"
	"testing"

	"agentrepo/internal/handoff"
)

func failedTargetRecord(code handoff.FailureCode) handoff.Record {
	record := deviceRecord(handoff.StatusFailed)
	record.FailureCode = code
	record.FailureMessage = "绑定失败"
	record.SourceHead = testHead
	record.CutID = "cut-1"
	record.TargetLineageID = "lin-target"
	record.TargetThreadID = "thread-1"
	record.TargetNativeKey = "native-1"
	record.TargetHomeID = "/home/codex"
	record.TargetFileInstanceID = "instance-1"
	record.TargetNativePath = "/home/codex/sessions/thread-1.jsonl"
	return record
}

func TestRetryTargetBindFailureKeepsNativeIdentity(t *testing.T) {
	record := failedTargetRecord(handoff.FailureTargetBindFailed)
	service, repo := newConfirmService(t, record, &fakeTargets{})
	got, err := service.Retry(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got.Status != handoff.StatusTargetCreating || got.Attempt != 1 ||
		got.TargetLineageID != "lin-target" || got.TargetThreadID != "thread-1" ||
		got.TargetNativeKey != "native-1" || got.FailureCode != "" {
		t.Fatalf("record = %+v", got)
	}
	if len(repo.events) != 1 || repo.events[0].Action != handoff.EventRetried ||
		repo.events[0].FromStatus != handoff.StatusFailed ||
		repo.events[0].ToStatus != handoff.StatusTargetCreating {
		t.Fatalf("events = %+v", repo.events)
	}
}

func TestRetryRequiresFailedStateAndAdmin(t *testing.T) {
	record := failedTargetRecord(handoff.FailureTargetCreateFailed)
	service, _ := newConfirmService(t, record, &fakeTargets{})
	if _, err := service.Retry(context.Background(), handoff.Caller{Principal: "user"}, record.ID); !errors.Is(err, handoff.ErrForbidden) {
		t.Fatalf("non-admin err = %v", err)
	}
	ok := deviceRecord(handoff.StatusSummaryReady)
	service2, _ := newConfirmService(t, ok, &fakeTargets{})
	if _, err := service2.Retry(context.Background(), admin, ok.ID); !errors.Is(err, handoff.ErrInvalidTransition) {
		t.Fatalf("wrong status err = %v", err)
	}
}
