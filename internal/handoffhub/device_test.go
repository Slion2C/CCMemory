package handoffhub_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
	"agentrepo/internal/sessions/redact"
)

const testHead = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type testRedactor struct{}

func (testRedactor) Text(value string) string { return redact.Text(value) }

func (testRedactor) RuleVersion() string { return redact.RuleVersion }

type fakeDeviceRepo struct {
	records map[string]handoff.Record
	events  []handoff.Event
}

func newFakeDeviceRepo(records ...handoff.Record) *fakeDeviceRepo {
	repo := &fakeDeviceRepo{records: map[string]handoff.Record{}}
	for _, record := range records {
		repo.records[record.ID] = record
	}
	return repo
}

func (f *fakeDeviceRepo) Handoff(_ context.Context, id string) (handoff.Record, error) {
	record, ok := f.records[id]
	if !ok {
		return handoff.Record{}, handoff.ErrNotFound
	}
	return record, nil
}

func (f *fakeDeviceRepo) UpdateHandoffWithEvent(_ context.Context, record handoff.Record, expected handoff.Status, event handoff.Event) error {
	current, ok := f.records[record.ID]
	if !ok {
		return handoff.ErrNotFound
	}
	if current.Status != expected {
		return handoff.ErrConflict
	}
	f.records[record.ID] = record
	f.events = append(f.events, event)
	return nil
}

func (f *fakeDeviceRepo) AssignedHandoffs(_ context.Context, deviceID string) ([]handoff.Record, error) {
	out := []handoff.Record{}
	for _, record := range f.records {
		if !record.Status.Active() {
			continue
		}
		if record.SourceDeviceID == deviceID || record.TargetDeviceID == deviceID {
			out = append(out, record)
		}
	}
	return out, nil
}

func deviceRecord(status handoff.Status) handoff.Record {
	return handoff.Record{
		ID:              "ho-1",
		Status:          status,
		SourceLineageID: "lin-source",
		SourceAgent:     "claude",
		SourceDeviceID:  "dev-source",
		SourceCWD:       "/work/repo",
		TargetAgent:     "codex",
		TargetDeviceID:  "dev-target",
		TargetCwd:       "/work/repo",
		CreatedAt:       testNow,
		UpdatedAt:       testNow,
	}
}

type fakeSummaryCAS struct {
	objects map[string][]byte
}

func newFakeSummaryCAS() *fakeSummaryCAS {
	return &fakeSummaryCAS{objects: map[string][]byte{}}
}

func (f *fakeSummaryCAS) PutSummary(_ context.Context, body []byte) (handoff.SummaryDigest, error) {
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	f.objects[digest] = append([]byte(nil), body...)
	return handoff.SummaryDigest{SHA256: digest, Bytes: int64(len(body))}, nil
}

func (f *fakeSummaryCAS) GetSummary(_ context.Context, digest string) ([]byte, error) {
	body, ok := f.objects[digest]
	if !ok {
		return nil, handoff.ErrSummaryNotFound
	}
	return body, nil
}

func TestDeviceReadsOwnHandoffOnly(t *testing.T) {
	record := deviceRecord(handoff.StatusReady)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	for _, deviceID := range []string{"dev-source", "dev-target"} {
		got, err := service.Get(context.Background(), deviceID, record.ID)
		if err != nil || got.ID != record.ID {
			t.Fatalf("get as %s = %+v, %v", deviceID, got, err)
		}
	}
	if _, err := service.Get(context.Background(), "dev-other", record.ID); !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("other device err = %v", err)
	}
	if _, err := service.Get(context.Background(), "", record.ID); !errors.Is(err, handoff.ErrForbidden) {
		t.Fatalf("empty device err = %v", err)
	}
	if _, err := service.Get(context.Background(), "dev-source", "missing"); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
}

func newDeviceService(repo *fakeDeviceRepo) *handoffhub.DeviceService {
	return handoffhub.NewDevice(repo, handoffhub.Options{Now: func() time.Time { return testNow }, Redactor: testRedactor{}})
}

func newDeviceServiceWithCAS(repo *fakeDeviceRepo, cas handoff.SummaryCAS) *handoffhub.DeviceService {
	return handoffhub.NewDevice(repo, handoffhub.Options{
		Now:       func() time.Time { return testNow },
		Summaries: cas,
		Redactor:  testRedactor{},
	})
}

const validSummaryBody = "## 主要请求和意图\n目标\n## 当前工作涉及的文件和代码片段\n文件\n## 所有用户消息\n原文\n## 待办任务\n任务\n## 正在的工作\n进行中\n## 下一步建议\n继续"

func summaryMetadataFor(body string) handoff.Summary {
	sum := sha256.Sum256([]byte(body))
	return handoff.Summary{
		SHA256:               hex.EncodeToString(sum[:]),
		Bytes:                int64(len(body)),
		TokensEstimated:      handoff.EstimateTokens(int64(len(body))),
		SkillVersion:         strings.Repeat("a", 64),
		RedactionRuleVersion: "redact-v1",
		RedactionCount:       1,
	}
}

func TestAssignedIncludesSourceWhileSummarizing(t *testing.T) {
	record := deviceRecord(handoff.StatusSummarizing)
	service := newDeviceService(newFakeDeviceRepo(record))

	got, err := service.Assigned(context.Background(), "dev-source")
	if err != nil {
		t.Fatalf("assigned: %v", err)
	}
	if len(got) != 1 || !handoff.HasRole(got[0].Roles, handoff.RoleSource) {
		t.Fatalf("assignments = %+v", got)
	}
	got, err = service.Assigned(context.Background(), "dev-target")
	if err != nil {
		t.Fatalf("assigned target: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("target assignment during summary = %+v", got)
	}
}

func TestSummaryUploadIsSourceDeviceAndSummarizingOnly(t *testing.T) {
	record := deviceRecord(handoff.StatusSummarizing)
	repo := newFakeDeviceRepo(record)
	cas := newFakeSummaryCAS()
	service := newDeviceServiceWithCAS(repo, cas)

	if _, err := service.UploadSummary(context.Background(), "dev-target", "ho-1", []byte(validSummaryBody)); !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("target upload err = %v", err)
	}
	ready := deviceRecord(handoff.StatusSummaryReady)
	repo.records["ho-1"] = ready
	if _, err := service.UploadSummary(context.Background(), "dev-source", "ho-1", []byte(validSummaryBody)); err == nil {
		t.Fatal("upload accepted after summary_ready")
	}

	repo.records["ho-1"] = record
	digest, err := service.UploadSummary(context.Background(), "dev-source", "ho-1", []byte(validSummaryBody))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if digest.SHA256 != summaryMetadataFor(validSummaryBody).SHA256 || digest.Bytes != int64(len(validSummaryBody)) {
		t.Fatalf("digest = %+v", digest)
	}
}

func TestSummaryUploadRejectsInvalidStructure(t *testing.T) {
	record := deviceRecord(handoff.StatusSummarizing)
	service := newDeviceServiceWithCAS(newFakeDeviceRepo(record), newFakeSummaryCAS())

	if _, err := service.UploadSummary(context.Background(), "dev-source", "ho-1", []byte("没有六段结构")); !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("invalid body err = %v", err)
	}
}

func TestSummaryReportMovesToSummaryReady(t *testing.T) {
	record := deviceRecord(handoff.StatusSummarizing)
	repo := newFakeDeviceRepo(record)
	cas := newFakeSummaryCAS()
	service := newDeviceServiceWithCAS(repo, cas)
	body := []byte(validSummaryBody)
	if _, err := service.UploadSummary(context.Background(), "dev-source", "ho-1", body); err != nil {
		t.Fatalf("upload: %v", err)
	}
	summary := summaryMetadataFor(validSummaryBody)

	got, err := service.ReportSummary(context.Background(), "dev-source", "ho-1", handoff.SummaryReport{
		Role: handoff.RoleSource, Passed: true, Summary: summary,
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusSummaryReady || got.SummarySHA256 != summary.SHA256 ||
		got.SummaryBytes != summary.Bytes || got.SummaryTokensEstimated != summary.TokensEstimated ||
		got.SkillVersion != summary.SkillVersion || got.RedactionRuleVersion != summary.RedactionRuleVersion ||
		got.RedactionCount != summary.RedactionCount {
		t.Fatalf("record = %+v", got)
	}
	if got.HubRedactionRuleVersion == "" || got.HubRedactionCount != 0 {
		t.Fatalf("hub redaction provenance = %+v", got)
	}
	if len(repo.events) != 1 || repo.events[0].Action != handoff.EventSummaryReport ||
		repo.events[0].FromStatus != handoff.StatusSummarizing || repo.events[0].ToStatus != handoff.StatusSummaryReady ||
		repo.events[0].SummarySHA256 != summary.SHA256 {
		t.Fatalf("events = %+v", repo.events)
	}

	events := len(repo.events)
	repeat, err := service.ReportSummary(context.Background(), "dev-source", "ho-1", handoff.SummaryReport{
		Role: handoff.RoleSource, Passed: true, Summary: summary,
	})
	if err != nil {
		t.Fatalf("repeat report: %v", err)
	}
	if repeat.Status != handoff.StatusSummaryReady || len(repo.events) != events {
		t.Fatalf("repeat changed state or wrote event: %+v (%d events)", repeat, len(repo.events))
	}
}

func TestSummaryReportRejectsMismatchedOrMissingBody(t *testing.T) {
	record := deviceRecord(handoff.StatusSummarizing)
	repo := newFakeDeviceRepo(record)
	cas := newFakeSummaryCAS()
	service := newDeviceServiceWithCAS(repo, cas)
	body := []byte(validSummaryBody)
	if _, err := service.UploadSummary(context.Background(), "dev-source", "ho-1", body); err != nil {
		t.Fatalf("upload: %v", err)
	}

	missing := summaryMetadataFor(validSummaryBody)
	missing.SHA256 = strings.Repeat("f", 64)
	if _, err := service.ReportSummary(context.Background(), "dev-source", "ho-1", handoff.SummaryReport{
		Role: handoff.RoleSource, Passed: true, Summary: missing,
	}); err == nil {
		t.Fatal("report accepted a digest the CAS does not hold")
	}

	wrongSize := summaryMetadataFor(validSummaryBody)
	wrongSize.Bytes++
	if _, err := service.ReportSummary(context.Background(), "dev-source", "ho-1", handoff.SummaryReport{
		Role: handoff.RoleSource, Passed: true, Summary: wrongSize,
	}); !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("wrong size err = %v", err)
	}
	if repo.records["ho-1"].Status != handoff.StatusSummarizing {
		t.Fatalf("invalid report changed status: %+v", repo.records["ho-1"])
	}
}

func TestSummaryReportFailureCodeIsDurableAndIdempotent(t *testing.T) {
	record := deviceRecord(handoff.StatusSummarizing)
	repo := newFakeDeviceRepo(record)
	service := newDeviceServiceWithCAS(repo, newFakeSummaryCAS())
	report := handoff.SummaryReport{
		Role: handoff.RoleSource, Passed: false,
		FailureCode: handoff.FailureSummarizeTimeout, Message: "超过 15 分钟",
	}

	got, err := service.ReportSummary(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailureSummarizeTimeout ||
		got.FailureMessage != "超过 15 分钟" {
		t.Fatalf("record = %+v", got)
	}
	events := len(repo.events)
	repeat, err := service.ReportSummary(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if repeat.Status != handoff.StatusFailed || repeat.FailureCode != handoff.FailureSummarizeTimeout || len(repo.events) != events {
		t.Fatalf("repeat = %+v (%d events)", repeat, len(repo.events))
	}
}

func TestSummaryReportRejectsOtherDevice(t *testing.T) {
	service := newDeviceServiceWithCAS(newFakeDeviceRepo(deviceRecord(handoff.StatusSummarizing)), newFakeSummaryCAS())
	_, err := service.ReportSummary(context.Background(), "dev-target", "ho-1", handoff.SummaryReport{
		Role: handoff.RoleSource, Passed: false, FailureCode: handoff.FailureSummarizeInvalid,
	})
	if !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("err = %v", err)
	}
}

func TestAssignedListsOnlyMatchingDeviceRoles(t *testing.T) {
	source := deviceRecord(handoff.StatusPreflighting)
	source.TargetDeviceID = "dev-other"
	target := deviceRecord(handoff.StatusRequested)
	target.ID = "ho-2"
	target.SourceDeviceID = "dev-other"
	done := deviceRecord(handoff.StatusReady)
	done.ID = "ho-3"
	repo := newFakeDeviceRepo(source, target, done)
	service := newDeviceService(repo)

	got, err := service.Assigned(context.Background(), "dev-source")
	if err != nil {
		t.Fatalf("assigned: %v", err)
	}
	if len(got) != 1 || got[0].Handoff.ID != "ho-1" {
		t.Fatalf("assignments = %+v", got)
	}
	if !handoff.HasRole(got[0].Roles, handoff.RoleSource) || handoff.HasRole(got[0].Roles, handoff.RoleTarget) {
		t.Fatalf("source roles = %+v", got[0].Roles)
	}

	got, err = service.Assigned(context.Background(), "dev-target")
	if err != nil {
		t.Fatalf("assigned target: %v", err)
	}
	if len(got) != 1 || got[0].Handoff.ID != "ho-2" || !handoff.HasRole(got[0].Roles, handoff.RoleTarget) {
		t.Fatalf("target assignments = %+v", got)
	}
}

func TestAssignedReturnsBothRolesWhenDeviceIsBothSides(t *testing.T) {
	record := deviceRecord(handoff.StatusRequested)
	record.TargetDeviceID = record.SourceDeviceID
	service := newDeviceService(newFakeDeviceRepo(record))

	got, err := service.Assigned(context.Background(), record.SourceDeviceID)
	if err != nil {
		t.Fatalf("assigned: %v", err)
	}
	if len(got) != 1 || !handoff.HasRole(got[0].Roles, handoff.RoleSource) || !handoff.HasRole(got[0].Roles, handoff.RoleTarget) {
		t.Fatalf("roles = %+v", got[0].Roles)
	}
}

func TestSourcePreflightStartsAndRecords(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusRequested))
	service := newDeviceService(repo)

	got, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: true, RepoKey: "git:repo", Commit: "abc123", TreeSHA: "tree123",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusPreflighting || got.SourcePreflight != handoff.PreflightPassed ||
		got.SourceRepoKey != "git:repo" || got.SourceCommit != "abc123" || got.SourceTreeSHA != "tree123" {
		t.Fatalf("record = %+v", got)
	}
	if len(repo.events) != 1 || repo.events[0].Action != handoff.EventPreflightReport ||
		repo.events[0].FromStatus != handoff.StatusRequested || repo.events[0].ToStatus != handoff.StatusPreflighting {
		t.Fatalf("events = %+v", repo.events)
	}
}

func TestBothPreflightsPassMovesToStopping(t *testing.T) {
	record := deviceRecord(handoff.StatusPreflighting)
	record.SourcePreflight = handoff.PreflightPassed
	record.SourceRepoKey = "git:repo"
	record.SourceCommit = "abc123"
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	got, err := service.ReportPreflight(context.Background(), "dev-target", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleTarget, Passed: true,
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusStopping || got.TargetPreflight != handoff.PreflightPassed {
		t.Fatalf("record = %+v", got)
	}
}

func TestTargetPreflightBeforeSourcePassesIsRejected(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusPreflighting))
	service := newDeviceService(repo)

	_, err := service.ReportPreflight(context.Background(), "dev-target", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleTarget, Passed: true,
	})
	if !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}

func TestPreflightFailureMovesToFailedWithoutStopping(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusRequested))
	service := newDeviceService(repo)

	got, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: false, Message: "源工作区有未提交修改",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailurePreflightFailed ||
		got.FailureMessage != "源工作区有未提交修改" || got.CutID != "" {
		t.Fatalf("record = %+v", got)
	}
}

func TestDeviceRoleMismatchIsRejected(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusRequested))
	service := newDeviceService(repo)

	_, err := service.ReportPreflight(context.Background(), "dev-target", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: true,
	})
	if !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("err = %v, want ErrWrongDevice", err)
	}
	_, err = service.ReportPreflight(context.Background(), "dev-other", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleTarget, Passed: true,
	})
	if !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("err = %v, want ErrWrongDevice", err)
	}
}

func TestRepeatedPreflightReportIsIdempotent(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusRequested))
	service := newDeviceService(repo)
	report := handoff.PreflightReport{Role: handoff.RoleSource, Passed: true, RepoKey: "git:repo", Commit: "abc123"}

	first, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	events := len(repo.events)
	second, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.Status != first.Status || len(repo.events) != events {
		t.Fatalf("repeat changed state or wrote an event: %+v (%d events)", second, len(repo.events))
	}
}

func TestStopReportNeedsEvidenceAndCut(t *testing.T) {
	record := deviceRecord(handoff.StatusStopping)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	_, err := service.ReportStop(context.Background(), "dev-source", "ho-1", handoff.StopReport{
		Role: handoff.RoleSource, Passed: true,
	})
	if !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	_, err = service.ReportStop(context.Background(), "dev-target", "ho-1", handoff.StopReport{
		Role: handoff.RoleSource, Passed: false, Message: "x",
	})
	if !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("target stop err = %v, want ErrWrongDevice", err)
	}
}

func TestStopReportMovesToSummarizingAndIsIdempotent(t *testing.T) {
	record := deviceRecord(handoff.StatusStopping)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)
	report := handoff.StopReport{
		Role:     handoff.RoleSource,
		Passed:   true,
		Evidence: handoff.StopEvidence{Supervisor: "windows-job", InputClosed: true, ActiveProcesses: 0, FinalHistoryHead: testHead},
		Cut:      handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "claude-v1", SourceCopyID: "copy-1"},
	}

	got, err := service.ReportStop(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got.Status != handoff.StatusSummarizing || got.CutID != "cut-1" ||
		got.SourceHead != testHead || got.SourceAdapterVersion != "claude-v1" || got.SourceCopyID != "copy-1" {
		t.Fatalf("record = %+v", got)
	}
	events := len(repo.events)
	repeat, err := service.ReportStop(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if repeat.Status != handoff.StatusSummarizing || len(repo.events) != events {
		t.Fatalf("repeat = %+v (%d events)", repeat, len(repo.events))
	}
}

func TestFailedStopReportKeepsCutEmpty(t *testing.T) {
	record := deviceRecord(handoff.StatusStopping)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	got, err := service.ReportStop(context.Background(), "dev-source", "ho-1", handoff.StopReport{
		Role: handoff.RoleSource, Passed: false, Message: "停止证明不完整",
	})
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailureStopFailed ||
		got.CutID != "" || got.FailureMessage != "停止证明不完整" {
		t.Fatalf("record = %+v", got)
	}
}

func TestStopReportMismatchedHeadIsRejected(t *testing.T) {
	record := deviceRecord(handoff.StatusStopping)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	_, err := service.ReportStop(context.Background(), "dev-source", "ho-1", handoff.StopReport{
		Role:     handoff.RoleSource,
		Passed:   true,
		Evidence: handoff.StopEvidence{Supervisor: "windows-job", InputClosed: true, ActiveProcesses: 0, FinalHistoryHead: testHead},
		Cut:      handoff.SourceCut{CutID: "cut-1", SourceHead: "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210", SourceAdapterVersion: "claude-v1"},
	})
	if !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
}

func TestReportOnTerminalRecordIsConflict(t *testing.T) {
	record := deviceRecord(handoff.StatusSummaryReady)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	_, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: true,
	})
	if !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}

func TestSummaryUploadRejectsContentThatStillNeedsRedaction(t *testing.T) {
	record := deviceRecord(handoff.StatusSummarizing)
	service := newDeviceServiceWithCAS(newFakeDeviceRepo(record), newFakeSummaryCAS())
	body := strings.Replace(validSummaryBody, "原文", "sk-ant-12345678901234567890", 1)
	if _, err := service.UploadSummary(context.Background(), "dev-source", "ho-1", []byte(body)); !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("unredacted summary err = %v", err)
	}
}
