package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/runner"
)

func bindFailure(err error, threadID string) bool {
	var typed *handoffengine.TargetCreateError
	return errors.As(err, &typed) &&
		typed.Proof == handoff.TargetCreateProofThreadExists &&
		typed.ThreadID == threadID
}

func TestCreateTargetReusesLocalReceiptAfterLostReport(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	native := filepath.Join(dataDir, "sessions", "thread-1.jsonl")
	record := targetRecordForApp(t, dataDir)
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	lines := codexTranscriptLinesFor("thread-1", handoff.InjectionMessage(record, body))
	codex := &fakeTargetCodex{
		result: appserver.CreateResult{
			ThreadID: "thread-1", NativePath: native, Recovered: true,
			FirstTurnCompleted: true, TurnStatus: "completed",
		},
		write: native,
		lines: lines,
	}
	device, _ := newTargetRunner(t, dataDir, home, codex, body)

	first, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	// A retry increments the attempt; the receipt is still the only proof of
	// the target session already created for this handoff.
	record.Attempt = 1
	second, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if codex.calls != 1 {
		t.Fatalf("lost report created a second native session: %d calls", codex.calls)
	}
	if second.ThreadID != first.ThreadID || second.NativePath != first.NativePath ||
		second.TurnStatus != "completed" || !second.Recovered {
		t.Fatalf("reused creation = %+v, first = %+v", second, first)
	}
}

func TestCreateTargetPersistsThreadBeforeBindFailure(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	native := filepath.Join(dataDir, "sessions", "thread-1.jsonl")
	record := targetRecordForApp(t, dataDir)
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	lines := codexTranscriptLinesFor("thread-1", handoff.InjectionMessage(record, body))
	if err := os.MkdirAll(filepath.Dir(native), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	codex := &fakeTargetCodex{
		result: appserver.CreateResult{ThreadID: "thread-1", NativePath: native},
		err:    &appserver.CreateError{Phase: "verify", ThreadID: "thread-1", Err: errors.New("注入消息缺失")},
	}
	device, _ := newTargetRunner(t, dataDir, home, codex, body)

	if _, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record}); !bindFailure(err, "thread-1") {
		t.Fatalf("first bind err = %v, want thread-existing bind failure", err)
	}
	second, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("second bind: %v", err)
	}
	if codex.calls != 1 {
		t.Fatalf("bind retry created a second native session: %d calls", codex.calls)
	}
	if second.ThreadID != "thread-1" {
		t.Fatalf("reused thread = %q", second.ThreadID)
	}
}

func TestCreateTargetDoesNotRecreateThreadWithoutNativePath(t *testing.T) {
	dataDir := t.TempDir()
	record := targetRecordForApp(t, dataDir)
	codex := &fakeTargetCodex{
		result: appserver.CreateResult{ThreadID: "thread-1"},
		err:    &appserver.CreateError{Phase: "verify", ThreadID: "thread-1", Err: errors.New("注入消息缺失")},
	}
	device, _ := newTargetRunner(t, dataDir, t.TempDir(), codex, "body")

	if _, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record}); !bindFailure(err, "thread-1") {
		t.Fatalf("first bind err = %v, want thread-existing bind failure", err)
	}
	if _, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record}); !bindFailure(err, "thread-1") {
		t.Fatalf("second bind err = %v, want thread-existing bind failure", err)
	}
	if codex.calls != 1 {
		t.Fatalf("thread without native path was recreated: %d calls", codex.calls)
	}
}

func TestCreateTargetRefusesCorruptLocalReceipt(t *testing.T) {
	dataDir := t.TempDir()
	record := targetRecordForApp(t, dataDir)
	dir := filepath.Join(dataDir, "handoff-targets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ho-1-0.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	codex := &fakeTargetCodex{result: appserver.CreateResult{ThreadID: "thread-1", NativePath: filepath.Join(dataDir, "x.jsonl")}}
	device, _ := newTargetRunner(t, dataDir, t.TempDir(), codex, "body")

	_, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	var typed *handoffengine.TargetCreateError
	if !errors.As(err, &typed) || typed.Proof != handoff.TargetCreateProofUnknown {
		t.Fatalf("corrupt receipt err = %v, want unknown proof", err)
	}
	if codex.calls != 0 {
		t.Fatalf("corrupt receipt created a native session: %d calls", codex.calls)
	}
}

func TestCreateTargetKeepsReceiptIdentityWhenSummaryUnavailable(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	native := filepath.Join(dataDir, "sessions", "thread-1.jsonl")
	record := targetRecordForApp(t, dataDir)
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	lines := codexTranscriptLinesFor("thread-1", handoff.InjectionMessage(record, body))
	codex := &fakeTargetCodex{
		result: appserver.CreateResult{ThreadID: "thread-1", NativePath: native, Recovered: true},
		write:  native,
		lines:  lines,
	}
	device, _ := newTargetRunner(t, dataDir, home, codex, body)

	if _, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	device.summary = func(context.Context, string, string) (handoff.SummaryContent, error) {
		return handoff.SummaryContent{}, errors.New("摘要下载失败")
	}
	record.Attempt = 1
	_, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	var typed *handoffengine.TargetCreateError
	if !errors.As(err, &typed) {
		t.Fatalf("err = %v, want TargetCreateError", err)
	}
	if typed.Proof != handoff.TargetCreateProofThreadExists || typed.ThreadID != "thread-1" ||
		typed.NativePath != native {
		t.Fatalf("receipt identity lost: %+v", typed)
	}
	if codex.calls != 1 {
		t.Fatalf("summary failure created a second target session: %d calls", codex.calls)
	}

	// Once the summary is available again, the retry binds the same thread.
	device.summary = func(context.Context, string, string) (handoff.SummaryContent, error) {
		return handoff.SummaryContent{Body: body}, nil
	}
	second, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("retry after summary failure: %v", err)
	}
	if second.ThreadID != "thread-1" || codex.calls != 1 {
		t.Fatalf("second = %+v, calls = %d", second, codex.calls)
	}
}

func TestReportTargetClearsReceiptOnlyWhenHubRecordsThread(t *testing.T) {
	dataDir := t.TempDir()
	if err := runner.Save(dataDir, runner.Identity{DeviceID: "device-target", Token: "token-1"}); err != nil {
		t.Fatal(err)
	}
	record := targetRecordForApp(t, dataDir)
	save := func() {
		t.Helper()
		if err := saveTargetReceipt(dataDir, record, appserver.CreateResult{
			ThreadID: "thread-1", NativePath: filepath.Join(dataDir, "sessions", "thread-1.jsonl"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	receiptExists := func() bool {
		t.Helper()
		_, found, err := loadTargetReceipt(dataDir, record)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}

	var reportErr error
	var last handoff.TargetReport
	device := &handoffRunner{
		dataDir: dataDir,
		reportTarget: func(_ context.Context, _, _ string, report handoff.TargetReport) (handoff.Record, error) {
			last = report
			return handoff.Record{}, reportErr
		},
	}

	// A failure without a thread identity leaves the Hub unable to resume the
	// session, so the receipt must survive.
	save()
	if _, err := device.ReportTarget(context.Background(), handoffengine.Task{Handoff: record}, handoff.TargetReport{
		Role: handoff.RoleTarget, Passed: false,
		FailureCode: handoff.FailureTargetUnavailable, CreateProof: handoff.TargetCreateProofNotStarted,
	}); err != nil {
		t.Fatalf("report unavailable: %v", err)
	}
	if last.FailureCode != handoff.FailureTargetUnavailable || !receiptExists() {
		t.Fatal("thread-less failure cleared the local receipt")
	}

	// A failure that names the thread records the identity; the receipt is no
	// longer needed.
	if _, err := device.ReportTarget(context.Background(), handoffengine.Task{Handoff: record}, handoff.TargetReport{
		Role: handoff.RoleTarget, Passed: false, FailureCode: handoff.FailureTargetCreateFailed,
		CreateProof:    handoff.TargetCreateProofThreadExists,
		TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1"},
	}); err != nil {
		t.Fatalf("report thread: %v", err)
	}
	if receiptExists() {
		t.Fatal("thread-bearing failure kept the local receipt")
	}

	// A transport error means the Hub did not accept the report.
	save()
	reportErr = errors.New("connection reset")
	if _, err := device.ReportTarget(context.Background(), handoffengine.Task{Handoff: record}, handoff.TargetReport{
		Role: handoff.RoleTarget, Passed: true, Recovered: true,
		TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1"},
	}); err == nil {
		t.Fatal("expected report error")
	}
	if !receiptExists() {
		t.Fatal("failed report cleared the local receipt")
	}

	// An accepted passed report records the identity.
	reportErr = nil
	if _, err := device.ReportTarget(context.Background(), handoffengine.Task{Handoff: record}, handoff.TargetReport{
		Role: handoff.RoleTarget, Passed: true, Recovered: true,
		TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1"},
	}); err != nil {
		t.Fatalf("report passed: %v", err)
	}
	if receiptExists() {
		t.Fatal("accepted passed report kept the local receipt")
	}
}
