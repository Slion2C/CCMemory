package handoff_test

import (
	"encoding/json"
	"strings"
	"testing"

	"agentrepo/internal/handoff"
)

func injectionRecord() handoff.Record {
	return handoff.Record{
		ID:                   "ho-1234",
		Status:               handoff.StatusTargetCreating,
		SourceLineageID:      "lin-source",
		SourceTitle:          "实现交接绑定",
		SourceAgent:          "claude",
		SourceDeviceID:       "dev-source",
		SourceCWD:            "/work/source",
		SourceHead:           "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		CutID:                "cut-abcdef",
		TargetAgent:          "codex",
		TargetDeviceID:       "dev-target",
		TargetCwd:            "/work/repo",
		SkillVersion:         "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		RedactionRuleVersion: "redact-v1",
		RedactionCount:       3,
	}
}

func TestInjectionMessageContainsSummaryProvenanceAndInstruction(t *testing.T) {
	body := "## 主要请求和意图\n目标\n## 所有用户消息\n原文\n"
	message := handoff.InjectionMessage(injectionRecord(), body)

	for _, want := range []string{
		"## 主要请求和意图\n目标",
		"---\n交接来源\n",
		"源会话：实现交接绑定（lin-source）",
		"源 Agent：claude",
		"源设备：dev-source",
		"源码切点：0123456789ab / cut-abcdef",
		"交接 ID：ho-1234",
		"摘要技能：handoff-summary@fedcba987654",
		"脱敏：3 处",
		"源工作目录：/work/source",
		"目标工作目录：/work/repo",
		"路径说明：摘要中的源绝对路径可能已不存在，请以目标工作目录为准。",
		handoff.InjectionInstruction,
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("注入消息缺少 %q：\n%s", want, message)
		}
	}
	if strings.HasSuffix(message, "\n\n") {
		t.Fatalf("注入消息有多余尾部空行：%q", message)
	}
	if got := strings.Count(message, handoff.InjectionInstruction); got != 1 {
		t.Fatalf("行为指令出现 %d 次", got)
	}
}

func TestInjectionMessageKeepsSummaryBeforeProvenance(t *testing.T) {
	body := "## 待办任务\n继续\n"
	message := handoff.InjectionMessage(injectionRecord(), body+"\r\n")
	summaryIndex := strings.Index(message, "## 待办任务")
	provenanceIndex := strings.Index(message, "交接来源")
	instructionIndex := strings.Index(message, handoff.InjectionInstruction)
	if !(summaryIndex >= 0 && summaryIndex < provenanceIndex && provenanceIndex < instructionIndex) {
		t.Fatalf("消息顺序不对：%d %d %d\n%s", summaryIndex, provenanceIndex, instructionIndex, message)
	}
}

func TestInjectionMessagePathNoteOnlyWhenWorkspacesDiffer(t *testing.T) {
	record := injectionRecord()
	record.SourceCWD = record.TargetCwd
	message := handoff.InjectionMessage(record, "body")
	if strings.Contains(message, "路径说明：") {
		t.Fatalf("相同工作区不应出现路径映射说明：\n%s", message)
	}
	if !strings.Contains(message, "源工作目录：/work/repo") ||
		!strings.Contains(message, "目标工作目录：/work/repo") {
		t.Fatalf("源与目标工作目录仍应可见：\n%s", message)
	}
}

func TestInjectionMessageOmitsUnknownSourceCWD(t *testing.T) {
	record := injectionRecord()
	record.SourceCWD = ""
	message := handoff.InjectionMessage(record, "body")
	if strings.Contains(message, "源工作目录：") || strings.Contains(message, "路径说明：") {
		t.Fatalf("未知源工作目录时不得编造映射：\n%s", message)
	}
	if !strings.Contains(message, "目标工作目录：/work/repo") {
		t.Fatalf("目标工作目录仍应可见：\n%s", message)
	}
}

func targetLines() []string {
	return []string{
		"{\"messages\":[]}\n",
		"{\"messages\":[{\"role\":\"user\",\"text\":\"hello\"}]}\n",
	}
}

func passedTargetReport(t *testing.T) handoff.TargetReport {
	t.Helper()
	head, err := handoff.HeadFromLines(targetLines())
	if err != nil {
		t.Fatal(err)
	}
	return handoff.TargetReport{
		Role:   handoff.RoleTarget,
		Passed: true,
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       "thread-1",
			NativeKey:      "native-key-1",
			NativePath:     "/home/codex/sessions/thread-1.jsonl",
			HomeID:         "/home/codex",
			FileInstanceID: "instance-1",
			CWD:            "/work/repo",
		},
		InjectedMessage: "injected",
		Lines:           targetLines(),
		Head:            head,
		Recovered:       true,
	}
}

func TestTargetReportAcceptsConsistentPassedReport(t *testing.T) {
	if err := passedTargetReport(t).Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestTargetReportRejectsHeadThatDoesNotMatchLines(t *testing.T) {
	report := passedTargetReport(t)
	report.Head.Hash = strings.Repeat("0", 64)
	if err := report.Validate(); err == nil {
		t.Fatal("head mismatch accepted")
	}
}

func TestTargetReportRejectsMissingInjectionOrDeviceIdentity(t *testing.T) {
	cases := map[string]func(*handoff.TargetReport){
		"no message":    func(r *handoff.TargetReport) { r.InjectedMessage = "" },
		"no thread":     func(r *handoff.TargetReport) { r.ThreadID = "" },
		"no native key": func(r *handoff.TargetReport) { r.NativeKey = "" },
		"no home":       func(r *handoff.TargetReport) { r.HomeID = "" },
		"no instance":   func(r *handoff.TargetReport) { r.FileInstanceID = "" },
		"no cwd":        func(r *handoff.TargetReport) { r.CWD = "" },
		"no lines":      func(r *handoff.TargetReport) { r.Lines = nil },
		"not recovered": func(r *handoff.TargetReport) { r.Recovered = false },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			report := passedTargetReport(t)
			mutate(&report)
			if err := report.Validate(); err == nil {
				t.Fatal("invalid report accepted")
			}
		})
	}
}

func TestTargetReportFailureNeedsTargetFailureCode(t *testing.T) {
	report := handoff.TargetReport{Role: handoff.RoleTarget, Passed: false, FailureCode: handoff.FailureTargetCreateFailed}
	if err := report.Validate(); err != nil {
		t.Fatalf("target_create_failed rejected: %v", err)
	}
	report.FailureCode = handoff.FailureSummarizeInvalid
	if err := report.Validate(); err == nil {
		t.Fatal("non-target failure code accepted")
	}
	if err := (handoff.TargetReport{Role: handoff.RoleSource, Passed: false, FailureCode: handoff.FailureTargetBindFailed}).Validate(); err == nil {
		t.Fatal("source role accepted for target report")
	}
}

func TestTargetReportAcceptsCreateFailureProofAndIdentity(t *testing.T) {
	withThread := handoff.TargetReport{
		Role:        handoff.RoleTarget,
		FailureCode: handoff.FailureTargetCreateFailed,
		CreateProof: handoff.TargetCreateProofThreadExists,
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:   "thread-1",
			NativePath: "/home/codex/sessions/thread-1.jsonl",
		},
		Message: "可恢复性验证失败",
	}
	if err := withThread.Validate(); err != nil {
		t.Fatalf("thread_exists failure rejected: %v", err)
	}
	notStarted := handoff.TargetReport{
		Role:        handoff.RoleTarget,
		FailureCode: handoff.FailureTargetCreateFailed,
		CreateProof: handoff.TargetCreateProofNotStarted,
	}
	if err := notStarted.Validate(); err != nil {
		t.Fatalf("not_started failure rejected: %v", err)
	}
	unknown := handoff.TargetReport{
		Role:        handoff.RoleTarget,
		FailureCode: handoff.FailureTargetCreateFailed,
		CreateProof: handoff.TargetCreateProofUnknown,
	}
	if err := unknown.Validate(); err != nil {
		t.Fatalf("unknown failure rejected: %v", err)
	}
}

func TestTargetReportRejectsContradictoryCreateProof(t *testing.T) {
	cases := map[string]handoff.TargetReport{
		"thread exists without identity": {
			Role:        handoff.RoleTarget,
			FailureCode: handoff.FailureTargetCreateFailed,
			CreateProof: handoff.TargetCreateProofThreadExists,
		},
		"not started with thread": {
			Role:           handoff.RoleTarget,
			FailureCode:    handoff.FailureTargetCreateFailed,
			CreateProof:    handoff.TargetCreateProofNotStarted,
			TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1"},
		},
		"unknown but names a thread": {
			Role:           handoff.RoleTarget,
			FailureCode:    handoff.FailureTargetCreateFailed,
			CreateProof:    handoff.TargetCreateProofUnknown,
			TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1"},
		},
		"unknown proof value": {
			Role:        handoff.RoleTarget,
			FailureCode: handoff.FailureTargetCreateFailed,
			CreateProof: handoff.TargetCreateProof("probably"),
		},
		"bind failure without thread": {
			Role:        handoff.RoleTarget,
			FailureCode: handoff.FailureTargetBindFailed,
			CreateProof: handoff.TargetCreateProofUnknown,
		},
		"bind failure with not started proof": {
			Role:           handoff.RoleTarget,
			FailureCode:    handoff.FailureTargetBindFailed,
			CreateProof:    handoff.TargetCreateProofNotStarted,
			TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1"},
		},
		"passed report with create proof": {
			Role:        handoff.RoleTarget,
			Passed:      true,
			CreateProof: handoff.TargetCreateProofThreadExists,
		},
	}
	for name, report := range cases {
		t.Run(name, func(t *testing.T) {
			if err := report.Validate(); err == nil {
				t.Fatal("contradictory report accepted")
			}
		})
	}
}

func TestRecordValidateRejectsUnknownTargetCreateProof(t *testing.T) {
	record := injectionRecord()
	record.Status = handoff.StatusFailed
	record.FailureCode = handoff.FailureTargetCreateFailed
	record.TargetCreateProof = handoff.TargetCreateProof("probably")
	if err := record.Validate(); err == nil {
		t.Fatal("unknown proof accepted")
	}
}

func TestRecordValidateRequiresTargetFieldsOnlyWhenPassed(t *testing.T) {
	record := injectionRecord()
	if err := record.Validate(); err != nil {
		t.Fatalf("target_creating record without target fields rejected: %v", err)
	}
}

func TestNormalizeTargetProofRepairsAndRejects(t *testing.T) {
	tests := []struct {
		name      string
		code      handoff.FailureCode
		proof     handoff.TargetCreateProof
		identity  handoff.TargetIdentity
		wantCode  handoff.FailureCode
		wantProof handoff.TargetCreateProof
		wantErr   bool
	}{
		{
			name: "bind failure without thread becomes locked creation failure",
			code: handoff.FailureTargetBindFailed, proof: handoff.TargetCreateProofUnknown,
			wantCode: handoff.FailureTargetCreateFailed, wantProof: handoff.TargetCreateProofUnknown,
		},
		{
			name: "bind failure with thread proves thread exists",
			code: handoff.FailureTargetBindFailed, proof: "",
			identity: handoff.TargetIdentity{ThreadID: "thread-1"},
			wantCode: handoff.FailureTargetBindFailed, wantProof: handoff.TargetCreateProofThreadExists,
		},
		{
			name: "unavailable without proof proves nothing started",
			code: handoff.FailureTargetUnavailable, proof: "",
			wantCode: handoff.FailureTargetUnavailable, wantProof: handoff.TargetCreateProofNotStarted,
		},
		{
			name: "creation failure without proof stays unknown",
			code: handoff.FailureTargetCreateFailed, proof: "",
			wantCode: handoff.FailureTargetCreateFailed, wantProof: handoff.TargetCreateProofUnknown,
		},
		{
			name: "creation failure with thread proves thread exists",
			code: handoff.FailureTargetCreateFailed, proof: "",
			identity: handoff.TargetIdentity{ThreadID: "thread-1"},
			wantCode: handoff.FailureTargetCreateFailed, wantProof: handoff.TargetCreateProofThreadExists,
		},
		{
			name: "not started must not carry a native path",
			code: handoff.FailureTargetCreateFailed, proof: handoff.TargetCreateProofNotStarted,
			identity: handoff.TargetIdentity{NativePath: "/home/codex/sessions/t.jsonl"},
			wantErr:  true,
		},
		{
			name: "unavailable must not carry a thread",
			code: handoff.FailureTargetUnavailable, proof: handoff.TargetCreateProofNotStarted,
			identity: handoff.TargetIdentity{ThreadID: "thread-1"},
			wantErr:  true,
		},
		{
			name: "thread exists proof needs a thread",
			code: handoff.FailureTargetCreateFailed, proof: handoff.TargetCreateProofThreadExists,
			wantErr: true,
		},
		{
			name: "unknown proof value",
			code: handoff.FailureTargetCreateFailed, proof: handoff.TargetCreateProof("probably"),
			wantErr: true,
		},
		{
			name: "unknown failure code",
			code: handoff.FailureSummarizeInvalid, proof: handoff.TargetCreateProofUnknown,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, proof, err := handoff.NormalizeTargetProof(tt.code, tt.proof, tt.identity)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("normalize accepted contradictory input: %q %q", code, proof)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalize: %v", err)
			}
			if code != tt.wantCode || proof != tt.wantProof {
				t.Fatalf("normalize = %q/%q, want %q/%q", code, proof, tt.wantCode, tt.wantProof)
			}
		})
	}
}

func TestTargetReportJSONInlinesIdentityFields(t *testing.T) {
	report := passedTargetReport(t)
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["threadId"] != "thread-1" || fields["nativePath"] != "/home/codex/sessions/thread-1.jsonl" {
		t.Fatalf("identity fields not inlined: %v", fields)
	}
	if _, ok := fields["TargetIdentity"]; ok {
		t.Fatalf("embedded identity leaked as a nested object: %v", fields)
	}
}
