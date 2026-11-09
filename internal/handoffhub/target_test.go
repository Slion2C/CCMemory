package handoffhub_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
)

type fakeBinder struct {
	calls   []handoffhub.TargetBinding
	copyID  string
	err     error
	failFor int
}

func (f *fakeBinder) BindHandoffTarget(_ context.Context, in handoffhub.TargetBinding) (string, error) {
	f.calls = append(f.calls, in)
	if f.err != nil {
		return "", f.err
	}
	if f.failFor > 0 && len(f.calls) <= f.failFor {
		return "", errors.New("历史导入失败")
	}
	if f.copyID != "" {
		return f.copyID, nil
	}
	return "copy-" + in.NativeKey, nil
}

func newDeviceServiceWithBinder(repo *fakeDeviceRepo, binder *fakeBinder) *handoffhub.DeviceService {
	return handoffhub.NewDevice(repo, handoffhub.Options{
		Now:      func() time.Time { return testNow },
		Binder:   binder,
		Redactor: testRedactor{},
	})
}

func newTargetDeviceService(t *testing.T, record handoff.Record, binder *fakeBinder) (*handoffhub.DeviceService, *fakeDeviceRepo, *fakeSummaryCAS, []byte) {
	t.Helper()
	repo := newFakeDeviceRepo(record)
	cas := newFakeSummaryCAS()
	body := []byte(validSummaryBody)
	if _, err := cas.PutSummary(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	service := handoffhub.NewDevice(repo, handoffhub.Options{
		Now:       func() time.Time { return testNow },
		Summaries: cas,
		Binder:    binder,
		Redactor:  testRedactor{},
	})
	return service, repo, cas, body
}

func targetRecord(t *testing.T) (handoff.Record, []byte) {
	t.Helper()
	record := deviceRecord(handoff.StatusTargetCreating)
	record.SourceTitle = "实现交接"
	record.SourceHead = testHead
	record.CutID = "cut-1"
	record.TargetLineageID = "lin-target"
	record.SummarySHA256 = summaryMetadataFor(validSummaryBody).SHA256
	record.SummaryBytes = int64(len(validSummaryBody))
	record.SummaryTokensEstimated = handoff.EstimateTokens(int64(len(validSummaryBody)))
	record.SkillVersion = strings.Repeat("a", 64)
	record.RedactionRuleVersion = "redact-v1"
	record.RedactionCount = 2
	return record, []byte(validSummaryBody)
}

func targetHistory(message string) []string {
	return []string{
		"{\"messages\":[{\"role\":\"user\",\"text\":" + quoteJSONText(message) + "}]}\n",
		"{\"messages\":[{\"role\":\"assistant\",\"text\":\"已收到\"}]}\n",
	}
}

// quoteJSONText encodes text as a JSON string without the surrounding callers
// needing to know the escaping rules.
func quoteJSONText(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func passingTargetReport(t *testing.T, record handoff.Record, body []byte) handoff.TargetReport {
	t.Helper()
	message := handoff.InjectionMessage(record, string(body))
	lines := targetHistory(message)
	head, err := handoff.HeadFromLines(lines)
	if err != nil {
		t.Fatal(err)
	}
	return handoff.TargetReport{
		Role:   handoff.RoleTarget,
		Passed: true,
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       "thread-1",
			NativeKey:      "native-1",
			NativePath:     "/home/codex/sessions/thread-1.jsonl",
			HomeID:         "/home/codex",
			FileInstanceID: "instance-1",
			CWD:            "/work/repo",
		},
		InjectedMessage: message,
		Lines:           lines,
		Head:            head,
		Recovered:       true,
		TurnStatus:      "completed",
	}
}

func TestAssignedIncludesTargetAtTargetCreating(t *testing.T) {
	record := deviceRecord(handoff.StatusTargetCreating)
	service := newDeviceService(newFakeDeviceRepo(record))
	got, err := service.Assigned(context.Background(), "dev-target")
	if err != nil {
		t.Fatalf("assigned: %v", err)
	}
	if len(got) != 1 || !handoff.HasRole(got[0].Roles, handoff.RoleTarget) {
		t.Fatalf("assignments = %+v", got)
	}
	if got, _ := service.Assigned(context.Background(), "dev-source"); len(got) != 0 {
		t.Fatalf("source assigned at target_creating: %+v", got)
	}
}

func TestDeviceSummaryIsTargetScoped(t *testing.T) {
	record, body := targetRecord(t)
	service, _, _, _ := newTargetDeviceService(t, record, &fakeBinder{})

	content, err := service.Summary(context.Background(), "dev-target", record.ID)
	if err != nil {
		t.Fatalf("target summary: %v", err)
	}
	if content.Body != string(body) {
		t.Fatalf("body = %q", content.Body)
	}
	if _, err := service.Summary(context.Background(), "dev-source", record.ID); !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("source read err = %v", err)
	}
	if _, err := service.Summary(context.Background(), "dev-other", record.ID); !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("other read err = %v", err)
	}
	missing := record
	missing.SummarySHA256 = ""
	serviceMissing := newDeviceServiceWithCAS(newFakeDeviceRepo(missing), newFakeSummaryCAS())
	if _, err := serviceMissing.Summary(context.Background(), "dev-target", missing.ID); !errors.Is(err, handoff.ErrSummaryNotFound) {
		t.Fatalf("missing summary err = %v", err)
	}
}

func TestTargetReportBindsCopyAndMarksReady(t *testing.T) {
	record, body := targetRecord(t)
	binder := &fakeBinder{}
	service, repo, _, _ := newTargetDeviceService(t, record, binder)
	report := passingTargetReport(t, record, body)

	got, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusReady || got.TargetCopyID != "copy-native-1" ||
		got.TargetNativeKey != "native-1" || got.TargetThreadID != "thread-1" ||
		got.TargetHomeID != "/home/codex" || got.TargetFileInstanceID != "instance-1" {
		t.Fatalf("record = %+v", got)
	}
	if len(binder.calls) != 1 {
		t.Fatalf("binder calls = %d", len(binder.calls))
	}
	call := binder.calls[0]
	if call.TargetLineageID != "lin-target" || call.DeviceID != "dev-target" ||
		call.NativeKey != "native-1" || call.ThreadID != "thread-1" ||
		len(call.Lines) != len(report.Lines) || call.Head != report.Head {
		t.Fatalf("binding = %+v", call)
	}
	if len(repo.events) != 1 || repo.events[0].Action != handoff.EventTargetReport ||
		repo.events[0].FromStatus != handoff.StatusTargetCreating ||
		repo.events[0].ToStatus != handoff.StatusReady {
		t.Fatalf("events = %+v", repo.events)
	}

	// Repeating the successful report returns ready and never binds again.
	repeat, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if repeat.Status != handoff.StatusReady || len(binder.calls) != 1 || len(repo.events) != 1 {
		t.Fatalf("repeat bound again: %+v calls=%d events=%d", repeat, len(binder.calls), len(repo.events))
	}
}

func TestTargetReportRejectsWrongDeviceAndInjection(t *testing.T) {
	record, body := targetRecord(t)
	binder := &fakeBinder{}
	service, repo, _, _ := newTargetDeviceService(t, record, binder)

	if _, err := service.ReportTarget(context.Background(), "dev-source", record.ID, passingTargetReport(t, record, body)); !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("wrong device err = %v", err)
	}
	bad := passingTargetReport(t, record, body)
	bad.InjectedMessage = "被篡改的消息"
	if _, err := service.ReportTarget(context.Background(), "dev-target", record.ID, bad); !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("tampered message err = %v", err)
	}
	if len(binder.calls) != 0 || repo.records[record.ID].Status != handoff.StatusTargetCreating {
		t.Fatalf("invalid report performed work: %+v", repo.records[record.ID])
	}
}

func TestTargetReportRejectsDifferentThreadAfterCreation(t *testing.T) {
	record, body := targetRecord(t)
	record.TargetThreadID = "thread-1"
	service := newDeviceServiceWithBinder(newFakeDeviceRepo(record), &fakeBinder{})
	report := passingTargetReport(t, record, body)
	report.ThreadID = "thread-2"
	report.NativeKey = "native-2"
	if _, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report); !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
}

func TestTargetBindFailureIsDurableAndRetryable(t *testing.T) {
	record, body := targetRecord(t)
	binder := &fakeBinder{failFor: 1}
	service, repo, _, _ := newTargetDeviceService(t, record, binder)
	report := passingTargetReport(t, record, body)

	got, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil {
		t.Fatalf("bind failure should be durable, got error: %v", err)
	}
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailureTargetBindFailed ||
		got.TargetThreadID != "thread-1" || got.TargetNativeKey != "native-1" ||
		got.TargetLineageID != "lin-target" {
		t.Fatalf("record = %+v", got)
	}
	if len(repo.events) != 1 || repo.events[0].ToStatus != handoff.StatusFailed {
		t.Fatalf("events = %+v", repo.events)
	}

	// Repeating the same failed report is idempotent.
	repeat, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil || repeat.FailureCode != handoff.FailureTargetBindFailed || len(binder.calls) != 1 {
		t.Fatalf("repeat = %+v, %v calls=%d", repeat, err, len(binder.calls))
	}
}

func TestTargetBindFailureRetriesWithSameNativeKey(t *testing.T) {
	record, body := targetRecord(t)
	binder := &fakeBinder{failFor: 1}
	repo := newFakeRepo()
	repo.records[record.ID] = record
	cas := newFakeSummaryCAS()
	if _, err := cas.PutSummary(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	service := handoffhub.NewDevice(repo, handoffhub.Options{
		Now: func() time.Time { return testNow }, Summaries: cas, Binder: binder, Redactor: testRedactor{},
	})
	report := passingTargetReport(t, record, body)

	failed, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil || failed.FailureCode != handoff.FailureTargetBindFailed {
		t.Fatalf("first bind = %+v, %v", failed, err)
	}
	adminService := handoffhub.New(repo, nil, handoffhub.Options{
		Agents:    testHubAgents{},
		Now:       func() time.Time { return testNow },
		Summaries: cas,
		Targets:   &fakeTargets{},
	})
	retried, err := adminService.Retry(context.Background(), admin, record.ID)
	if err != nil || retried.Status != handoff.StatusTargetCreating || retried.TargetThreadID != "thread-1" {
		t.Fatalf("retry = %+v, %v", retried, err)
	}
	ready, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil {
		t.Fatalf("second bind: %v", err)
	}
	if ready.Status != handoff.StatusReady || ready.TargetThreadID != "thread-1" ||
		ready.TargetNativeKey != "native-1" || len(binder.calls) != 2 {
		t.Fatalf("ready = %+v, binds = %d", ready, len(binder.calls))
	}
}

func TestTargetCreateFailureStoresProofAndNativeIdentity(t *testing.T) {
	record, _ := targetRecord(t)
	repo := newFakeRepo()
	repo.records[record.ID] = record
	service := handoffhub.NewDevice(repo, handoffhub.Options{
		Now: func() time.Time { return testNow }, Binder: &fakeBinder{}, Redactor: testRedactor{},
	})
	report := handoff.TargetReport{
		Role:           handoff.RoleTarget,
		Passed:         false,
		FailureCode:    handoff.FailureTargetCreateFailed,
		CreateProof:    handoff.TargetCreateProofThreadExists,
		TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1", NativePath: "/home/codex/sessions/thread-1.jsonl"},
		Message:        "thread/resume 无法验证注入消息",
	}
	got, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailureTargetCreateFailed ||
		got.TargetCreateProof != handoff.TargetCreateProofThreadExists ||
		got.TargetThreadID != "thread-1" || got.TargetNativePath != "/home/codex/sessions/thread-1.jsonl" {
		t.Fatalf("record = %+v", got)
	}
	if len(repo.events) != 1 || repo.events[0].ToStatus != handoff.StatusFailed ||
		repo.events[0].FailureCode != handoff.FailureTargetCreateFailed {
		t.Fatalf("events = %+v", repo.events)
	}

	// Retry must keep the same thread and route to bind, not create again.
	adminService := handoffhub.New(repo, nil, handoffhub.Options{
		Agents: testHubAgents{},
		Now:    func() time.Time { return testNow },
	})
	retried, err := adminService.Retry(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if retried.Status != handoff.StatusTargetCreating || retried.TargetThreadID != "thread-1" ||
		retried.TargetCreateProof != handoff.TargetCreateProofThreadExists {
		t.Fatalf("retried = %+v", retried)
	}
}

func TestTargetCreateFailureWithoutEvidenceStaysLocked(t *testing.T) {
	record, _ := targetRecord(t)
	repo := newFakeRepo()
	repo.records[record.ID] = record
	service := handoffhub.NewDevice(repo, handoffhub.Options{
		Now: func() time.Time { return testNow }, Binder: &fakeBinder{}, Redactor: testRedactor{},
	})
	report := handoff.TargetReport{
		Role:        handoff.RoleTarget,
		Passed:      false,
		FailureCode: handoff.FailureTargetCreateFailed,
		CreateProof: handoff.TargetCreateProofUnknown,
		Message:     "app-server 在未返回线程 ID 时断开",
	}
	got, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.TargetCreateProof != handoff.TargetCreateProofUnknown || got.TargetThreadID != "" {
		t.Fatalf("record = %+v", got)
	}
	adminService := handoffhub.New(repo, nil, handoffhub.Options{
		Agents: testHubAgents{},
		Now:    func() time.Time { return testNow },
	})
	if _, err := adminService.Retry(context.Background(), admin, record.ID); !errors.Is(err, handoff.ErrNotRetryable) {
		t.Fatalf("locked retry err = %v", err)
	}
}

func TestTargetCreateFailureProvenNotStartedRetriesCreation(t *testing.T) {
	record, _ := targetRecord(t)
	repo := newFakeRepo()
	repo.records[record.ID] = record
	service := handoffhub.NewDevice(repo, handoffhub.Options{
		Now: func() time.Time { return testNow }, Binder: &fakeBinder{}, Redactor: testRedactor{},
	})
	report := handoff.TargetReport{
		Role:        handoff.RoleTarget,
		Passed:      false,
		FailureCode: handoff.FailureTargetCreateFailed,
		CreateProof: handoff.TargetCreateProofNotStarted,
		Message:     "app-server 启动失败",
	}
	if _, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report); err != nil {
		t.Fatalf("report: %v", err)
	}
	adminService := handoffhub.New(repo, nil, handoffhub.Options{
		Agents: testHubAgents{},
		Now:    func() time.Time { return testNow },
	})
	retried, err := adminService.Retry(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if retried.Status != handoff.StatusTargetCreating || retried.TargetThreadID != "" ||
		retried.TargetCreateProof != handoff.TargetCreateProofNotStarted {
		t.Fatalf("retried = %+v", retried)
	}
}

func TestTargetCreateFailureMovesToFailed(t *testing.T) {
	record, _ := targetRecord(t)
	service, repo, _, _ := newTargetDeviceService(t, record, &fakeBinder{})
	report := handoff.TargetReport{
		Role:        handoff.RoleTarget,
		Passed:      false,
		FailureCode: handoff.FailureTargetCreateFailed,
		Message:     "app-server 无法创建线程",
	}
	got, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailureTargetCreateFailed ||
		got.FailureMessage != "app-server 无法创建线程" {
		t.Fatalf("record = %+v", got)
	}
	repeat, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report)
	if err != nil || repeat.Status != handoff.StatusFailed || len(repo.events) != 1 {
		t.Fatalf("repeat = %+v, %v events=%d", repeat, err, len(repo.events))
	}
}

func TestTargetReportVerifiesFirstUserMessageAndRecordsTurnEvidence(t *testing.T) {
	record, body := targetRecord(t)
	service, repo, _, _ := newTargetDeviceService(t, record, &fakeBinder{})
	got, err := service.ReportTarget(context.Background(), "dev-target", record.ID, passingTargetReport(t, record, body))
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusReady || got.TargetTurnStatus != "completed" || !got.TargetRecovered {
		t.Fatalf("record = %+v", got)
	}
	if repo.events[len(repo.events)-1].ToStatus != handoff.StatusReady {
		t.Fatalf("events = %+v", repo.events)
	}
}

func TestTargetReportRejectsHistoryWhoseFirstUserMessageIsNotTheInjection(t *testing.T) {
	record, body := targetRecord(t)
	service, _, _, _ := newTargetDeviceService(t, record, &fakeBinder{})
	report := passingTargetReport(t, record, body)
	report.Lines = targetHistory("另一条用户消息")
	head, err := handoff.HeadFromLines(report.Lines)
	if err != nil {
		t.Fatal(err)
	}
	report.Head = head
	if _, err := service.ReportTarget(context.Background(), "dev-target", record.ID, report); !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("mismatched history err = %v", err)
	}
}
