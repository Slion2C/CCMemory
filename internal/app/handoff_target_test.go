package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
)

type fakeTargetCodex struct {
	req        appserver.CreateRequest
	result     appserver.CreateResult
	err        error
	write      string
	lines      []string
	calls      int
	probeCaps  appserver.Capabilities
	probeErr   error
	probeCalls int
	probeCWD   string
}

func (f *fakeTargetCodex) Probe(_ context.Context, cwd string) (appserver.Capabilities, error) {
	f.probeCalls++
	f.probeCWD = cwd
	return f.probeCaps, f.probeErr
}

func (f *fakeTargetCodex) Create(_ context.Context, req appserver.CreateRequest) (appserver.CreateResult, error) {
	f.calls++
	f.req = req
	if f.err != nil {
		// The real client returns the partial native identity alongside a
		// CreateError so the caller can resume the thread instead of recreating.
		return f.result, f.err
	}
	if f.write != "" {
		body := strings.Join(f.lines, "")
		if err := os.MkdirAll(filepath.Dir(f.write), 0o700); err != nil {
			return appserver.CreateResult{}, err
		}
		if err := os.WriteFile(f.write, []byte(body), 0o600); err != nil {
			return appserver.CreateResult{}, err
		}
	}
	return f.result, nil
}

func codexTranscriptLinesFor(id, message string) []string {
	return []string{
		"{\"timestamp\":\"2026-11-08T00:00:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":" + quoteJSON(id) + ",\"cwd\":\"/work/repo\"}}\n",
		"{\"timestamp\":\"2026-11-08T00:00:01Z\",\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":" + quoteJSON(message) + "}]}}\n",
	}
}

func codexTranscriptLines(message string) []string {
	return codexTranscriptLinesFor("thread-1", message)
}

func quoteJSON(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func targetRecordForApp(t *testing.T, dataDir string) handoff.Record {
	t.Helper()
	return handoff.Record{
		ID:                   "ho-1",
		Status:               handoff.StatusTargetCreating,
		SourceLineageID:      "lin-source",
		SourceTitle:          "实现交接绑定",
		SourceAgent:          "claude",
		SourceDeviceID:       "dev-source",
		SourceHead:           strings.Repeat("a", 64),
		CutID:                "cut-1",
		TargetAgent:          "codex",
		TargetDeviceID:       "dev-target",
		TargetCwd:            filepath.Join(dataDir, "work"),
		TargetLineageID:      "lin-target",
		SkillVersion:         strings.Repeat("b", 64),
		RedactionRuleVersion: "redact-v1",
		RedactionCount:       4,
	}
}

func newTargetRunner(t *testing.T, dataDir, home string, fake *fakeTargetCodex, body string) (*handoffRunner, *codexTargetCreator) {
	t.Helper()
	if err := runner.Save(dataDir, runner.Identity{DeviceID: "device-target", Token: "token-1"}); err != nil {
		t.Fatal(err)
	}
	device := &handoffRunner{
		dataDir: dataDir,
		summary: func(context.Context, string, string) (handoff.SummaryContent, error) {
			return handoff.SummaryContent{Body: body}, nil
		},
	}
	creator := &codexTargetCreator{
		dataDir: dataDir, codexHome: home,
		engine:   agentstate.New(codex.State{}),
		token:    device.token,
		summary:  device.summaryContent,
		newCodex: func() (handoffTargetCodex, error) { return fake, nil },
	}
	device.adapters = newHandoffAdapters(nil, []targetAdapter{creator})
	return device, creator
}

func TestCreateTargetInjectsSummaryProvenanceAndReadsTranscript(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	native := filepath.Join(dataDir, "sessions", "thread-1.jsonl")
	record := targetRecordForApp(t, dataDir)
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	wantMessage := handoff.InjectionMessage(record, body)
	lines := codexTranscriptLinesFor("thread-1", wantMessage)
	codex := &fakeTargetCodex{
		result: appserver.CreateResult{ThreadID: "app-thread-1", NativePath: native, Recovered: true, FirstTurnCompleted: true, TurnStatus: "completed"},
		write:  native,
		lines:  lines,
	}
	device, _ := newTargetRunner(t, dataDir, home, codex, body)

	creation, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	if codex.req.Message != wantMessage || codex.req.CWD != record.TargetCwd {
		t.Fatalf("app-server request = %+v", codex.req)
	}
	for _, want := range []string{"实现交接绑定", "lin-source", "claude", "dev-source", "cut-1", "ho-1", "脱敏：4 处", handoff.InjectionInstruction} {
		if !strings.Contains(codex.req.Message, want) {
			t.Fatalf("注入消息缺少 %q", want)
		}
	}
	if creation.ThreadID != "app-thread-1" || creation.NativeKey != sessions.Key("codex", "thread-1") ||
		creation.HomeID != home || creation.FileInstanceID == "" ||
		creation.InjectedMessage != wantMessage || len(creation.Lines) != len(lines) {
		t.Fatalf("creation = %+v", creation)
	}
	wantHead, _ := handoff.HeadFromLines(creation.Lines)
	if creation.Head != wantHead || creation.Head.Records != int64(len(lines)) {
		t.Fatalf("head = %+v, want %+v (%d records)", creation.Head, wantHead, len(lines))
	}
	if creation.TurnStatus != "completed" || !creation.FirstTurnCompleted || !creation.Recovered {
		t.Fatalf("turn evidence = %+v", creation)
	}
}

func TestCreateTargetReusesRecordedThreadWithoutCreating(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	native := filepath.Join(dataDir, "sessions", "thread-1.jsonl")
	record := targetRecordForApp(t, dataDir)
	record.TargetThreadID = "thread-1"
	record.TargetNativePath = native
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	lines := codexTranscriptLines(handoff.InjectionMessage(record, body))
	if err := os.MkdirAll(filepath.Dir(native), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	codex := &fakeTargetCodex{result: appserver.CreateResult{ThreadID: "wrong", NativePath: "wrong"}}
	device, _ := newTargetRunner(t, dataDir, home, codex, body)

	creation, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	if codex.calls != 0 {
		t.Fatalf("reused thread still created a second session: %d", codex.calls)
	}
	if creation.ThreadID != "thread-1" || creation.InjectedMessage != handoff.InjectionMessage(record, body) {
		t.Fatalf("creation = %+v", creation)
	}
}

func TestCreateTargetMapsCreateErrorProofAndIdentity(t *testing.T) {
	dataDir := t.TempDir()
	native := filepath.Join(dataDir, "sessions", "thread-1.jsonl")
	cases := []struct {
		name      string
		result    appserver.CreateResult
		err       error
		wantProof handoff.TargetCreateProof
		wantID    string
	}{
		{
			name:      "process start failed",
			err:       &appserver.CreateError{Phase: "start", Err: errors.New("无法启动进程")},
			wantProof: handoff.TargetCreateProofNotStarted,
		},
		{
			name:      "app-server initialize failed",
			err:       &appserver.CreateError{Phase: "initialize", Err: errors.New("初始化失败")},
			wantProof: handoff.TargetCreateProofNotStarted,
		},
		{
			name:      "thread start lost its response",
			err:       &appserver.CreateError{Phase: "thread/start", Err: errors.New("RPC 断开")},
			wantProof: handoff.TargetCreateProofUnknown,
		},
		{
			name:      "recoverability verification failed after creation",
			result:    appserver.CreateResult{ThreadID: "thread-1", NativePath: native},
			err:       &appserver.CreateError{Phase: "verify", ThreadID: "thread-1", Err: errors.New("注入消息缺失")},
			wantProof: handoff.TargetCreateProofThreadExists,
			wantID:    "thread-1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := targetRecordForApp(t, dataDir)
			codex := &fakeTargetCodex{result: tc.result, err: tc.err}
			device, _ := newTargetRunner(t, dataDir, t.TempDir(), codex, "body")
			_, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
			var typed *handoffengine.TargetCreateError
			if !errors.As(err, &typed) {
				t.Fatalf("err = %v, want TargetCreateError", err)
			}
			if typed.Proof != tc.wantProof || typed.ThreadID != tc.wantID {
				t.Fatalf("proof = %+v, want proof=%q thread=%q", typed, tc.wantProof, tc.wantID)
			}
			if tc.wantProof == handoff.TargetCreateProofThreadExists && typed.NativePath != native {
				t.Fatalf("native path = %q, want %q", typed.NativePath, native)
			}
		})
	}
}

func TestCreateTargetMapsMissingNativeFileToBindFailure(t *testing.T) {
	dataDir := t.TempDir()
	record := targetRecordForApp(t, dataDir)
	record.TargetThreadID = "thread-1"
	record.TargetNativePath = filepath.Join(dataDir, "missing.jsonl")
	device, _ := newTargetRunner(t, dataDir, t.TempDir(), &fakeTargetCodex{}, "body")
	_, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	if !errors.Is(err, handoffengine.ErrTargetBindFailed) {
		t.Fatalf("err = %v, want ErrTargetBindFailed", err)
	}
}

func TestCreateTargetRejectsThreadWithoutInjection(t *testing.T) {
	dataDir := t.TempDir()
	native := filepath.Join(dataDir, "sessions", "thread-1.jsonl")
	record := targetRecordForApp(t, dataDir)
	record.TargetThreadID = "thread-1"
	record.TargetNativePath = native
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	lines := codexTranscriptLines("另一条用户消息")
	if err := os.MkdirAll(filepath.Dir(native), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	device, _ := newTargetRunner(t, dataDir, t.TempDir(), &fakeTargetCodex{}, body)
	_, err := device.CreateTarget(context.Background(), handoffengine.Task{Handoff: record})
	var typed *handoffengine.TargetCreateError
	if !errors.As(err, &typed) {
		t.Fatalf("err = %v, want TargetCreateError", err)
	}
	if typed.Proof != handoff.TargetCreateProofThreadExists || typed.ThreadID != "thread-1" {
		t.Fatalf("proof = %+v", typed)
	}
}

func TestPreflightTargetProbesAppServerBeforeStopping(t *testing.T) {
	dataDir := t.TempDir()
	record := targetRecordForApp(t, dataDir)
	codex := &fakeTargetCodex{probeErr: errors.New("版本不在支持范围")}
	device, creator := newTargetRunner(t, dataDir, t.TempDir(), codex, "body")
	creator.probeTarget = func(context.Context, string, string, string) (agentstate.Target, error) {
		return agentstate.Target{AgentVersion: "0.166.0", AuthReady: true}, nil
	}
	outcome, err := device.PreflightTarget(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if outcome.Passed || !strings.Contains(outcome.Message, "app-server") {
		t.Fatalf("outcome = %+v", outcome)
	}
	if codex.probeCalls != 1 || codex.probeCWD != record.TargetCwd {
		t.Fatalf("probe calls = %d, cwd = %q", codex.probeCalls, codex.probeCWD)
	}
}
