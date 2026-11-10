package handoff_test

import (
	"errors"
	"testing"
	"time"

	"agentrepo/internal/handoff"
)

func TestFailureCodesDescribeReasonAndRetryability(t *testing.T) {
	codes := []handoff.FailureCode{
		handoff.FailurePreflightFailed,
		handoff.FailureStopFailed,
		handoff.FailureSummarizeTimeout,
		handoff.FailureSummarizeInvalid,
		handoff.FailureTargetUnavailable,
		handoff.FailureTargetCreateFailed,
		handoff.FailureTargetBindFailed,
	}
	for _, code := range codes {
		info, ok := code.Describe()
		if !ok {
			t.Fatalf("code %q has no description", code)
		}
		if info.Code != code {
			t.Fatalf("code %q description has code %q", code, info.Code)
		}
		if info.Message == "" {
			t.Fatalf("code %q has empty reason", code)
		}
		if !info.Retryable {
			t.Fatalf("code %q should be retryable", code)
		}
		if !code.Valid() || !code.Retryable() {
			t.Fatalf("code %q validity mismatch", code)
		}
	}
	if _, ok := handoff.FailureCode("no_such_code").Describe(); ok {
		t.Fatal("unknown code described as valid")
	}
	if handoff.FailureCode("no_such_code").Valid() {
		t.Fatal("unknown code reported valid")
	}
}

func TestDecideFailedFromEveryActiveStage(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	active := []handoff.Status{
		handoff.StatusRequested,
		handoff.StatusPreflighting,
		handoff.StatusStopping,
		handoff.StatusSummarizing,
		handoff.StatusSummaryReady,
		handoff.StatusTargetCreating,
	}
	for _, status := range active {
		t.Run(string(status), func(t *testing.T) {
			got, effects, err := handoff.DecideFailed(recordAt(status), handoff.FailurePreflightFailed, "目标设备离线", now)
			if err != nil {
				t.Fatalf("fail: %v", err)
			}
			if got.Status != handoff.StatusFailed {
				t.Fatalf("status = %q", got.Status)
			}
			if got.FailureCode != handoff.FailurePreflightFailed || got.FailureMessage != "目标设备离线" {
				t.Fatalf("failure = %q / %q", got.FailureCode, got.FailureMessage)
			}
			if !got.UpdatedAt.Equal(now) {
				t.Fatalf("updatedAt = %v", got.UpdatedAt)
			}
			if len(effects) != 0 {
				t.Fatalf("effects = %v", effects)
			}
		})
	}

	for _, status := range []handoff.Status{handoff.StatusReady, handoff.StatusCancelled, handoff.StatusFailed} {
		before := recordAt(status)
		if status == handoff.StatusFailed {
			before.FailureCode = handoff.FailureStopFailed
		}
		got, _, err := handoff.DecideFailed(before, handoff.FailureStopFailed, "x", now)
		if !errors.Is(err, handoff.ErrInvalidTransition) {
			t.Fatalf("fail from %q err = %v", status, err)
		}
		if got != (handoff.Record{}) {
			t.Fatalf("fail from %q mutated output", status)
		}
	}

	got, _, err := handoff.DecideFailed(recordAt(handoff.StatusSummarizing), handoff.FailureCode("nope"), "x", now)
	if err == nil || got != (handoff.Record{}) {
		t.Fatalf("unknown failure code accepted: %+v %v", got, err)
	}
}

func TestDecideRetryRoutes(t *testing.T) {
	now := time.Date(2026, 11, 8, 13, 0, 0, 0, time.UTC)
	tests := []struct {
		code       handoff.FailureCode
		wantStatus handoff.Status
		wantEffect handoff.EffectKind
	}{
		{handoff.FailurePreflightFailed, handoff.StatusPreflighting, handoff.EffectPreflight},
		{handoff.FailureStopFailed, handoff.StatusStopping, handoff.EffectStopSource},
		{handoff.FailureSummarizeTimeout, handoff.StatusSummarizing, handoff.EffectSummarize},
		{handoff.FailureSummarizeInvalid, handoff.StatusSummarizing, handoff.EffectSummarize},
		{handoff.FailureTargetUnavailable, handoff.StatusPreflighting, handoff.EffectPreflight},
		{handoff.FailureTargetCreateFailed, handoff.StatusTargetCreating, handoff.EffectCreateTarget},
		{handoff.FailureTargetBindFailed, handoff.StatusTargetCreating, handoff.EffectBindTarget},
	}
	for _, tt := range tests {
		t.Run(string(tt.code), func(t *testing.T) {
			r := recordAt(handoff.StatusFailed)
			r.FailureCode = tt.code
			r.FailureMessage = "原因"
			r.Attempt = 2
			if tt.code == handoff.FailureTargetCreateFailed {
				r.TargetCreateProof = handoff.TargetCreateProofNotStarted
			}

			got, effects, err := handoff.DecideRetry(r, now)
			if err != nil {
				t.Fatalf("retry: %v", err)
			}
			if got.Status != tt.wantStatus {
				t.Fatalf("status = %q, want %q", got.Status, tt.wantStatus)
			}
			if got.FailureCode != "" || got.FailureMessage != "" {
				t.Fatalf("failure not cleared: %q / %q", got.FailureCode, got.FailureMessage)
			}
			if got.Attempt != 3 {
				t.Fatalf("attempt = %d, want 3", got.Attempt)
			}
			mustEffects(t, effects, tt.wantEffect)
		})
	}

	if _, _, err := handoff.DecideRetry(recordAt(handoff.StatusSummarizing), now); !errors.Is(err, handoff.ErrInvalidTransition) {
		t.Fatalf("retry from summarizing err = %v", err)
	}
	r := recordAt(handoff.StatusFailed)
	r.FailureCode = handoff.FailureCode("nope")
	if _, _, err := handoff.DecideRetry(r, now); !errors.Is(err, handoff.ErrNotRetryable) {
		t.Fatalf("retry unknown code err = %v", err)
	}
}

func TestDecideRetryTargetCreateRequiresProof(t *testing.T) {
	now := time.Date(2026, 11, 8, 13, 45, 0, 0, time.UTC)

	t.Run("thread exists binds the same native session", func(t *testing.T) {
		r := recordAt(handoff.StatusFailed)
		r.FailureCode = handoff.FailureTargetCreateFailed
		r.TargetCreateProof = handoff.TargetCreateProofThreadExists
		r.TargetThreadID = "thread-1"
		r.TargetNativePath = "/home/codex/sessions/thread-1.jsonl"

		got, effects, err := handoff.DecideRetry(r, now)
		if err != nil {
			t.Fatalf("retry: %v", err)
		}
		if got.Status != handoff.StatusTargetCreating || got.TargetThreadID != "thread-1" ||
			got.TargetCreateProof != handoff.TargetCreateProofThreadExists {
			t.Fatalf("record = %+v", got)
		}
		mustEffects(t, effects, handoff.EffectBindTarget)
	})

	t.Run("proven not started creates again", func(t *testing.T) {
		r := recordAt(handoff.StatusFailed)
		r.FailureCode = handoff.FailureTargetCreateFailed
		r.TargetCreateProof = handoff.TargetCreateProofNotStarted

		got, effects, err := handoff.DecideRetry(r, now)
		if err != nil {
			t.Fatalf("retry: %v", err)
		}
		if got.Status != handoff.StatusTargetCreating || got.TargetThreadID != "" {
			t.Fatalf("record = %+v", got)
		}
		mustEffects(t, effects, handoff.EffectCreateTarget)
	})

	for _, proof := range []handoff.TargetCreateProof{handoff.TargetCreateProofUnknown, ""} {
		t.Run("no evidence locks "+string(proof), func(t *testing.T) {
			r := recordAt(handoff.StatusFailed)
			r.FailureCode = handoff.FailureTargetCreateFailed
			r.TargetCreateProof = proof
			got, effects, err := handoff.DecideRetry(r, now)
			if !errors.Is(err, handoff.ErrNotRetryable) {
				t.Fatalf("retry err = %v", err)
			}
			if got != (handoff.Record{}) || len(effects) != 0 {
				t.Fatalf("locked retry produced %+v / %v", got, effects)
			}
		})
	}

	t.Run("thread proof without identity locks", func(t *testing.T) {
		r := recordAt(handoff.StatusFailed)
		r.FailureCode = handoff.FailureTargetCreateFailed
		r.TargetCreateProof = handoff.TargetCreateProofThreadExists
		if _, _, err := handoff.DecideRetry(r, now); !errors.Is(err, handoff.ErrNotRetryable) {
			t.Fatalf("retry err = %v", err)
		}
	})
	t.Run("not started proof with identity locks", func(t *testing.T) {
		r := recordAt(handoff.StatusFailed)
		r.FailureCode = handoff.FailureTargetCreateFailed
		r.TargetCreateProof = handoff.TargetCreateProofNotStarted
		r.TargetThreadID = "thread-1"
		if _, _, err := handoff.DecideRetry(r, now); !errors.Is(err, handoff.ErrNotRetryable) {
			t.Fatalf("retry err = %v", err)
		}
	})
}

func TestRetryPlanningMatchesFailureInfo(t *testing.T) {
	cases := []struct {
		code  handoff.FailureCode
		label string
	}{
		{handoff.FailurePreflightFailed, "重新预检"},
		{handoff.FailureStopFailed, "重试停止源会话"},
		{handoff.FailureSummarizeTimeout, "用同一源码切点重试摘要"},
		{handoff.FailureSummarizeInvalid, "用同一源码切点重试摘要"},
		{handoff.FailureTargetUnavailable, "重新预检后重试"},
		{handoff.FailureTargetBindFailed, "用同一原生会话重试绑定"},
		{handoff.FailureTargetCreateFailed, "重试创建目标会话"},
	}
	for _, tc := range cases {
		t.Run(string(tc.code), func(t *testing.T) {
			info, ok := tc.code.Describe()
			if !ok {
				t.Fatalf("code %q has no description", tc.code)
			}
			if !info.Retryable {
				t.Fatalf("code %q is not retryable", tc.code)
			}
			if info.RetryLabel != tc.label {
				t.Fatalf("retry label = %q, want %q", info.RetryLabel, tc.label)
			}
		})
	}
}

func TestRetryHintMatchesRetryPlan(t *testing.T) {
	base := recordAt(handoff.StatusFailed)
	cases := []struct {
		name    string
		mutate  func(*handoff.Record)
		label   string
		blocked string
	}{
		{"preflight", func(r *handoff.Record) { r.FailureCode = handoff.FailurePreflightFailed }, "重新预检", ""},
		{"stop", func(r *handoff.Record) { r.FailureCode = handoff.FailureStopFailed }, "重试停止源会话", ""},
		{"summarize", func(r *handoff.Record) { r.FailureCode = handoff.FailureSummarizeInvalid }, "用同一源码切点重试摘要", ""},
		{"unavailable", func(r *handoff.Record) { r.FailureCode = handoff.FailureTargetUnavailable }, "重新预检后重试", ""},
		{"bind", func(r *handoff.Record) { r.FailureCode = handoff.FailureTargetBindFailed }, "用同一原生会话重试绑定", ""},
		{"create thread", func(r *handoff.Record) {
			r.FailureCode = handoff.FailureTargetCreateFailed
			r.TargetCreateProof = handoff.TargetCreateProofThreadExists
			r.TargetThreadID = "thread-1"
		}, "用同一原生会话重试绑定", ""},
		{"create safe", func(r *handoff.Record) {
			r.FailureCode = handoff.FailureTargetCreateFailed
			r.TargetCreateProof = handoff.TargetCreateProofNotStarted
		}, "重试创建目标会话", ""},
		{"create locked", func(r *handoff.Record) {
			r.FailureCode = handoff.FailureTargetCreateFailed
			r.TargetCreateProof = handoff.TargetCreateProofUnknown
		}, "", "无法证明目标会话未启动，交接保持锁定"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := base
			tc.mutate(&record)
			label, blocked := handoff.RetryHint(record)
			if label != tc.label || blocked != tc.blocked {
				t.Fatalf("hint = %q / %q, want %q / %q", label, blocked, tc.label, tc.blocked)
			}
			_, _, err := handoff.RetryPlan(record)
			switch {
			case tc.blocked != "":
				if !errors.Is(err, handoff.ErrNotRetryable) {
					t.Fatalf("blocked hint plans a retry: %v", err)
				}
			case err != nil:
				t.Fatalf("retryable hint failed: %v", err)
			}
		})
	}
}

func TestPreflightRetryClearsBothResults(t *testing.T) {
	now := time.Date(2026, 11, 8, 13, 30, 0, 0, time.UTC)
	r := recordAt(handoff.StatusFailed)
	r.FailureCode = handoff.FailurePreflightFailed
	r.SourcePreflight = handoff.PreflightPassed
	r.SourcePreflightMessage = "旧结果"
	r.SourceRepoKey = "git:repo"
	r.SourceCommit = "abc123"
	r.SourceTreeSHA = "tree123"
	r.TargetPreflight = handoff.PreflightFailed
	r.TargetPreflightMessage = "目标工作区脏"

	got, effects, err := handoff.DecideRetry(r, now)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got.SourcePreflight != handoff.PreflightPending || got.TargetPreflight != handoff.PreflightPending ||
		got.SourcePreflightMessage != "" || got.SourceRepoKey != "" || got.SourceCommit != "" || got.SourceTreeSHA != "" ||
		got.TargetPreflightMessage != "" {
		t.Fatalf("preflight results not cleared: %+v", got)
	}
	mustEffects(t, effects, handoff.EffectPreflight)
}

func TestStopRetryKeepsPreflightResults(t *testing.T) {
	now := time.Date(2026, 11, 8, 13, 30, 0, 0, time.UTC)
	r := recordAt(handoff.StatusFailed)
	r.FailureCode = handoff.FailureStopFailed
	r.SourcePreflight = handoff.PreflightPassed
	r.TargetPreflight = handoff.PreflightPassed

	got, _, err := handoff.DecideRetry(r, now)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got.SourcePreflight != handoff.PreflightPassed || got.TargetPreflight != handoff.PreflightPassed {
		t.Fatalf("stop retry dropped preflight results: %+v", got)
	}
}

func TestDecideCancelBoundary(t *testing.T) {
	now := time.Date(2026, 11, 8, 14, 0, 0, 0, time.UTC)
	for _, status := range []handoff.Status{
		handoff.StatusRequested,
		handoff.StatusPreflighting,
		handoff.StatusStopping,
		handoff.StatusSummarizing,
		handoff.StatusSummaryReady,
	} {
		got, effects, err := handoff.DecideCancelled(recordAt(status), now)
		if err != nil {
			t.Fatalf("cancel from %q: %v", status, err)
		}
		if got.Status != handoff.StatusCancelled {
			t.Fatalf("cancel from %q status = %q", status, got.Status)
		}
		if len(effects) != 0 {
			t.Fatalf("cancel effects = %v", effects)
		}
	}
	for _, status := range []handoff.Status{
		handoff.StatusTargetCreating,
		handoff.StatusReady,
		handoff.StatusFailed,
		handoff.StatusCancelled,
	} {
		before := recordAt(status)
		if status == handoff.StatusFailed {
			before.FailureCode = handoff.FailureStopFailed
		}
		got, _, err := handoff.DecideCancelled(before, now)
		if !errors.Is(err, handoff.ErrInvalidTransition) {
			t.Fatalf("cancel from %q err = %v", status, err)
		}
		if got != (handoff.Record{}) {
			t.Fatalf("cancel from %q returned %+v", status, got)
		}
	}
}

func TestDecideRegenerateKeepsOldSummaryAndIncrementsAttempt(t *testing.T) {
	now := time.Date(2026, 11, 8, 15, 0, 0, 0, time.UTC)
	r := recordAt(handoff.StatusSummaryReady)
	r.Attempt = 1
	r.SummarySHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	r.SummaryBytes = 20
	r.SummaryTokensEstimated = 5
	r.SkillVersion = "skill"
	r.RedactionRuleVersion = "rules"
	r.RedactionCount = 2

	got, effects, err := handoff.DecideRegenerate(r, now)
	if err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if got.Status != handoff.StatusSummarizing {
		t.Fatalf("status = %q", got.Status)
	}
	if got.Attempt != 2 {
		t.Fatalf("attempt = %d", got.Attempt)
	}
	if got.SummarySHA256 != r.SummarySHA256 || got.SummaryBytes != r.SummaryBytes {
		t.Fatalf("old summary lost: %+v", got)
	}
	mustEffects(t, effects, handoff.EffectSummarize)

	if _, _, err := handoff.DecideRegenerate(recordAt(handoff.StatusSummarizing), now); !errors.Is(err, handoff.ErrInvalidTransition) {
		t.Fatalf("regenerate from summarizing err = %v", err)
	}
}
