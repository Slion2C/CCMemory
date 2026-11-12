package sessions

import (
	"errors"
	"testing"
	"time"
)

func pendingApproval() ApprovalRequest {
	return ApprovalRequest{
		ID: "approval-1", SessionKey: "session-1", RunID: "run-1", DeviceID: "dev",
		Revision: 7, Action: "command", Title: "run tests",
		Options:   []string{DecisionAllowOnce, DecisionDeny},
		ExpiresAt: time.Now().UTC().Add(time.Minute), State: ApprovalPending,
	}
}

// The revision binds an answer to the exact prompt the caller saw. It must be
// checked even when the same decision is already recorded, otherwise a stale
// client gets a success for a prompt it never read.
func TestApprovalDecideChecksRevisionBeforeIdempotentSuccess(t *testing.T) {
	now := time.Now().UTC()
	request := pendingApproval()
	if err := ApprovalDecide(&request, 7, DecisionAllowOnce, "admin", now); err != nil {
		t.Fatal(err)
	}
	if request.State != ApprovalDecided || request.Decision != DecisionAllowOnce {
		t.Fatalf("decision not recorded: %+v", request)
	}
	// Repeating the same decision at the same revision is idempotent.
	if err := ApprovalDecide(&request, 7, DecisionAllowOnce, "admin", now); err != nil {
		t.Fatalf("repeat decision: %v", err)
	}
	// The same decision at another revision did not answer this prompt.
	if err := ApprovalDecide(&request, 8, DecisionAllowOnce, "admin", now); !errors.Is(err, ErrApprovalConflict) {
		t.Fatalf("stale revision accepted: %v", err)
	}
	// A different decision always conflicts.
	if err := ApprovalDecide(&request, 7, DecisionDeny, "admin", now); !errors.Is(err, ErrApprovalConflict) {
		t.Fatalf("opposite decision accepted: %v", err)
	}
}

func TestApprovalDecideRefusesExpiredAndUnknownOptions(t *testing.T) {
	now := time.Now().UTC()
	expired := pendingApproval()
	expired.ExpiresAt = now.Add(-time.Second)
	if err := ApprovalDecide(&expired, 7, DecisionAllowOnce, "admin", now); !errors.Is(err, ErrApprovalExpired) {
		t.Fatalf("expired prompt: %v", err)
	}
	// A decision the prompt never offered is invalid, not merely conflicting.
	narrow := pendingApproval()
	narrow.Options = []string{DecisionDeny}
	if err := ApprovalDecide(&narrow, 7, DecisionAllowOnce, "admin", now); !errors.Is(err, ErrApprovalInvalid) {
		t.Fatalf("unoffered option: %v", err)
	}
}

// A decision carries the digest of the prompt it answered, so the same answer
// cannot be replayed against a rewritten prompt with the same id and revision.
func TestApprovalDigestChangesWithPromptContent(t *testing.T) {
	first := pendingApproval()
	base, err := ApprovalDigest(first)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := first
	rewritten.Title = "run something else"
	other, err := ApprovalDigest(rewritten)
	if err != nil {
		t.Fatal(err)
	}
	if base == other {
		t.Fatal("digest did not change when the prompt changed")
	}
	// A prompt that only differs in identity also differs in digest.
	moved := first
	moved.RunID = "run-2"
	movedDigest, _ := ApprovalDigest(moved)
	if base == movedDigest {
		t.Fatal("digest ignored the run identity")
	}
}

func TestApprovalConfirmOnlyAcceptsTheRecordedDecision(t *testing.T) {
	now := time.Now().UTC()
	request := pendingApproval()
	if err := ApprovalDecide(&request, 7, DecisionDeny, "admin", now); err != nil {
		t.Fatal(err)
	}
	// Confirming a decision the phone never made is a conflict.
	if err := ApprovalConfirm(&request, DecisionAllowOnce, true, "", now); !errors.Is(err, ErrApprovalConflict) {
		t.Fatalf("foreign confirmation: %v", err)
	}
	if err := ApprovalConfirm(&request, DecisionDeny, true, "", now); err != nil {
		t.Fatal(err)
	}
	if request.State != ApprovalConfirmed || request.ConfirmedAt == nil {
		t.Fatalf("confirmation not recorded: %+v", request)
	}
	// An unknown provider outcome is recorded as unknown, never as confirmed.
	uncertain := pendingApproval()
	if err := ApprovalDecide(&uncertain, 7, DecisionAllowOnce, "admin", now); err != nil {
		t.Fatal(err)
	}
	if err := ApprovalConfirm(&uncertain, DecisionAllowOnce, false, "provider-error", now); err != nil {
		t.Fatal(err)
	}
	if uncertain.State != ApprovalUnknown || uncertain.ConfirmedAt != nil || uncertain.ErrorCode != "provider-error" {
		t.Fatalf("uncertain outcome: %+v", uncertain)
	}
	// A pending prompt cannot be confirmed at all.
	stillPending := pendingApproval()
	if err := ApprovalConfirm(&stillPending, DecisionAllowOnce, true, "", now); !errors.Is(err, ErrApprovalConflict) {
		t.Fatal("a pending prompt was confirmed without a decision")
	}
}
