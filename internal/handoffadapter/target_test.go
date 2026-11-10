package handoffadapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/sessions/redact"
)

const targetBody = "## 主要请求和意图\n目标\n## 当前工作涉及的文件和代码片段\n文件\n## 所有用户消息\n请实现摘要\n## 待办任务\n继续\n## 正在的工作\n摘要\n## 下一步建议\n确认\n"

type fakeTargetNative struct {
	agent       string
	home        string
	probe       handoffadapter.NativeProbe
	created     handoffadapter.CreatedSession
	createErr   error
	createCalls int
	read        handoffengine.TargetCreation
	readErr     error
	readReq     handoffadapter.ReadRequest
}

func (f *fakeTargetNative) Agent() string         { return f.agent }
func (f *fakeTargetNative) Home() (string, error) { return f.home, nil }
func (f *fakeTargetNative) Probe(context.Context, handoff.Record) (handoffadapter.NativeProbe, error) {
	return f.probe, nil
}
func (f *fakeTargetNative) CreateSession(_ context.Context, req handoffadapter.CreateRequest) (handoffadapter.CreatedSession, error) {
	f.createCalls++
	return f.created, f.createErr
}
func (f *fakeTargetNative) ReadSession(_ context.Context, req handoffadapter.ReadRequest) (handoffengine.TargetCreation, error) {
	f.readReq = req
	return f.read, f.readErr
}

func targetRecord() handoff.Record {
	return handoff.Record{
		ID: "ho-1", Status: handoff.StatusTargetCreating, Attempt: 1,
		SourceLineageID: "lin-source", SourceTitle: "实现交接", SourceAgent: "claude",
		SourceDeviceID: "dev-source", SourceHead: strings.Repeat("a", 64),
		CutID: "cut-1", TargetAgent: "codex", TargetDeviceID: "dev-target",
		TargetCwd: "/work/repo", SkillVersion: strings.Repeat("b", 64), RedactionCount: 1,
	}
}

func targetTask(record handoff.Record) handoffengine.Task {
	return handoffengine.Task{Handoff: record}
}

func creationFor(message string) handoffengine.TargetCreation {
	text := redact.Text(message)
	raw, _ := json.Marshal(map[string]any{
		"messages": []map[string]string{{"role": "user", "text": text}},
	})
	lines := []string{string(raw) + "\n"}
	head, _ := handoff.HeadFromLines(lines)
	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID: "thread-1", NativeKey: "codex:thread-1",
			NativePath: "/home/codex/sessions/thread-1.jsonl",
			HomeID:     "/home/codex", FileInstanceID: "instance-1", CWD: "/work/repo",
		},
		Lines: lines, Head: head,
	}
}

func newTargetPipeline(t *testing.T, dataDir string, native *fakeTargetNative, body string) *handoffadapter.Target {
	t.Helper()
	return handoffadapter.NewTarget(handoffadapter.TargetConfig{
		DeviceConfig: handoffadapter.DeviceConfig{
			DataDir: dataDir,
			Display: "Codex",
			Token:   func() (string, bool) { return "ard_test", true },
		},
		Download: func(context.Context, string, string) (handoff.SummaryContent, error) {
			return handoff.SummaryContent{Body: body}, nil
		},
	}, native)
}

func TestTargetReadsReceiptBeforeCreatingAgain(t *testing.T) {
	record := targetRecord()
	dataDir := t.TempDir()
	store := handoffadapter.ReceiptStore{DataDir: dataDir}
	if err := store.Save(record, handoffadapter.CreatedSession{
		ThreadID: "thread-1", NativePath: "/home/codex/sessions/thread-1.jsonl", CWD: "/work/repo",
	}); err != nil {
		t.Fatal(err)
	}
	message := handoff.InjectionMessage(record, targetBody)
	native := &fakeTargetNative{
		agent: "codex", home: "/home/codex",
		read: creationFor(message),
		// Creating again would be a second native session; the receipt must win.
		created: handoffadapter.CreatedSession{ThreadID: "thread-should-not-exist"},
	}
	pipeline := newTargetPipeline(t, dataDir, native, targetBody)
	creation, err := pipeline.CreateTarget(context.Background(), targetTask(record))
	if err != nil {
		t.Fatal(err)
	}
	if native.createCalls != 0 {
		t.Fatalf("native creation called %d times despite receipt", native.createCalls)
	}
	if creation.InjectedMessage != message || !creation.Recovered {
		t.Fatalf("creation = %+v", creation)
	}
	if native.readReq.ThreadID != "thread-1" || native.readReq.InjectedMessage != message {
		t.Fatalf("read request = %+v", native.readReq)
	}
}

func TestTargetSavesReceiptBeforeReadingTranscript(t *testing.T) {
	record := targetRecord()
	dataDir := t.TempDir()
	message := handoff.InjectionMessage(record, targetBody)
	native := &fakeTargetNative{
		agent: "codex", home: "/home/codex",
		created: handoffadapter.CreatedSession{
			ThreadID: "thread-1", NativePath: "/home/codex/sessions/thread-1.jsonl",
			TurnStatus: "completed", FirstTurnCompleted: true, Recovered: true,
		},
		read: creationFor(message),
	}
	pipeline := newTargetPipeline(t, dataDir, native, targetBody)
	creation, err := pipeline.CreateTarget(context.Background(), targetTask(record))
	if err != nil {
		t.Fatal(err)
	}
	if creation.TurnStatus != "completed" || !creation.FirstTurnCompleted {
		t.Fatalf("turn evidence = %+v", creation)
	}
	store := handoffadapter.ReceiptStore{DataDir: dataDir}
	receipt, found, err := store.Load(record)
	if err != nil || !found || receipt.ThreadID != "thread-1" {
		t.Fatalf("receipt after create = %+v %v %v", receipt, found, err)
	}
}

func TestTargetRejectsTranscriptWhoseFirstMessageIsNotTheInjection(t *testing.T) {
	record := targetRecord()
	dataDir := t.TempDir()
	other := creationFor("另一个用户消息")
	native := &fakeTargetNative{
		agent: "codex", home: "/home/codex",
		created: handoffadapter.CreatedSession{
			ThreadID: "thread-1", NativePath: "/home/codex/sessions/thread-1.jsonl", Recovered: true,
		},
		read: other,
	}
	pipeline := newTargetPipeline(t, dataDir, native, targetBody)
	_, err := pipeline.CreateTarget(context.Background(), targetTask(record))
	if err == nil || !strings.Contains(err.Error(), "首条用户消息不是注入消息") {
		t.Fatalf("wrong injection accepted: %v", err)
	}
	var createErr *handoffengine.TargetCreateError
	if !errors.As(err, &createErr) || createErr.Proof != handoff.TargetCreateProofThreadExists {
		t.Fatalf("error proof = %+v", err)
	}
	// The receipt is still durable so a retry can bind this thread.
	if receipt, found, _ := (handoffadapter.ReceiptStore{DataDir: dataDir}).Load(record); !found || receipt.ThreadID != "thread-1" {
		t.Fatalf("receipt lost after bind failure: %+v %v", receipt, found)
	}
}

func TestTargetMapsNativeCreationErrors(t *testing.T) {
	tests := []struct {
		name      string
		nativeErr error
		wantUnav  bool
		wantProof handoff.TargetCreateProof
	}{
		{
			name:      "unavailable before creation",
			nativeErr: &handoffadapter.NativeError{Kind: handoffadapter.NativeUnavailable, Err: errors.New("启动失败")},
			wantUnav:  true,
			wantProof: handoff.TargetCreateProofUnknown,
		},
		{
			name:      "proven not started",
			nativeErr: &handoffadapter.NativeError{Kind: handoffadapter.NativeInvalid, Proof: handoff.TargetCreateProofNotStarted, Err: errors.New("校验失败")},
			wantProof: handoff.TargetCreateProofNotStarted,
		},
		{
			name:      "unknown failure",
			nativeErr: &handoffadapter.NativeError{Kind: handoffadapter.NativeUnknown, Err: errors.New("无法判断")},
			wantProof: handoff.TargetCreateProofUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := targetRecord()
			native := &fakeTargetNative{
				agent: "codex", home: "/home/codex", createErr: tt.nativeErr,
			}
			pipeline := newTargetPipeline(t, t.TempDir(), native, targetBody)
			_, err := pipeline.CreateTarget(context.Background(), targetTask(record))
			if err == nil {
				t.Fatal("creation error not reported")
			}
			if got := errors.Is(err, handoffengine.ErrTargetUnavailable); got != tt.wantUnav {
				t.Fatalf("unavailable = %v, want %v: %v", got, tt.wantUnav, err)
			}
			var createErr *handoffengine.TargetCreateError
			if !errors.As(err, &createErr) {
				t.Fatalf("error type = %T", err)
			}
			if createErr.Proof != tt.wantProof {
				t.Fatalf("proof = %q, want %q", createErr.Proof, tt.wantProof)
			}
		})
	}
}

func TestTargetProbeFormatsCapabilityFailures(t *testing.T) {
	native := &fakeTargetNative{agent: "codex", probe: handoffadapter.NativeProbe{
		AgentVersion: "0.166.0", AuthReady: false, AuthDetail: "未登录",
	}}
	pipeline := newTargetPipeline(t, t.TempDir(), native, targetBody)
	outcome := pipeline.Probe(context.Background(), targetTask(targetRecord()))
	if outcome.Passed || outcome.Message != "未登录" {
		t.Fatalf("probe = %+v", outcome)
	}
}
