package handoffadapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/handoffengine"
)

type fakeCodexTargetClient struct {
	createResult appserver.CreateResult
	createErr    error
	createReq    appserver.CreateRequest
	probeErr     error
}

func (f *fakeCodexTargetClient) Probe(context.Context, string) (appserver.Capabilities, error) {
	return appserver.Capabilities{Version: "0.166.0"}, f.probeErr
}
func (f *fakeCodexTargetClient) Create(_ context.Context, req appserver.CreateRequest) (appserver.CreateResult, error) {
	f.createReq = req
	return f.createResult, f.createErr
}

func writeCodexTranscript(t *testing.T, home, sessionID, cwd, message string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "rollout-"+sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{
		"timestamp": "2026-11-09T00:00:00Z", "type": "session_meta",
		"payload": map[string]any{"id": sessionID, "cwd": cwd},
	})
	user, _ := json.Marshal(map[string]any{
		"timestamp": "2026-11-09T00:00:01Z", "type": "response_item",
		"payload": map[string]any{
			"type": "message", "role": "user",
			"content": []map[string]string{{"type": "input_text", "text": message}},
		},
	})
	assistant, _ := json.Marshal(map[string]any{
		"timestamp": "2026-11-09T00:00:02Z", "type": "response_item",
		"payload": map[string]any{
			"type": "message", "role": "assistant",
			"content": []map[string]string{{"type": "output_text", "text": "已收到"}},
		},
	})
	if err := os.WriteFile(path, []byte(string(meta)+"\n"+string(user)+"\n"+string(assistant)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newCodexTargetPipeline(t *testing.T, dataDir string, client *fakeCodexTargetClient, body, home string) *handoffadapter.Target {
	t.Helper()
	return handoffadapter.NewCodexTarget(
		handoffadapter.TargetConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: dataDir, Display: "Codex",
				Token: func() (string, bool) { return "ard_test", true },
			},
			Download: func(context.Context, string, string) (handoff.SummaryContent, error) {
				return handoff.SummaryContent{Body: body}, nil
			},
		},
		handoffadapter.CodexConfig{
			Home:            home,
			ProbeTarget:     fakeProbe("0.166.0"),
			NewTargetClient: func(string) (handoffadapter.CodexTargetClient, error) { return client, nil },
		},
	)
}

func TestCodexTargetCreatesThreadAndBindsTranscript(t *testing.T) {
	workspace := t.TempDir()
	home := t.TempDir()
	sessionID := "0192aaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	record := targetRecord()
	record.TargetAgent = "codex"
	record.TargetCwd = workspace
	message := handoff.InjectionMessage(record, targetBody)
	path := writeCodexTranscript(t, home, sessionID, workspace, message)
	client := &fakeCodexTargetClient{createResult: appserver.CreateResult{
		ThreadID: sessionID, NativePath: path, TurnStatus: "completed",
		FirstTurnCompleted: true, Recovered: true,
	}}
	pipeline := newCodexTargetPipeline(t, t.TempDir(), client, targetBody, home)
	creation, err := pipeline.CreateTarget(context.Background(), targetTask(record))
	if err != nil {
		t.Fatal(err)
	}
	if creation.ThreadID != sessionID || creation.NativePath != path || !creation.Recovered {
		t.Fatalf("creation = %+v", creation)
	}
	if client.createReq.CWD != workspace || client.createReq.Message != message {
		t.Fatalf("create request = %+v", client.createReq)
	}
	if first, ok := handoff.FirstUserMessage(creation.Lines); !ok || first != message {
		t.Fatalf("first user message = %q", first)
	}
}

func TestCodexTargetMapsCreateErrorProofs(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantUnav  bool
		wantProof handoff.TargetCreateProof
	}{
		{
			name:      "start failure proves not started",
			err:       &appserver.CreateError{Phase: "start", Err: appserver.ErrStart},
			wantUnav:  true,
			wantProof: handoff.TargetCreateProofNotStarted,
		},
		{
			name:      "turn failure keeps unknown",
			err:       &appserver.CreateError{Phase: "turn", Err: errors.New("轮次失败")},
			wantProof: handoff.TargetCreateProofUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := targetRecord()
			record.TargetAgent = "codex"
			record.TargetCwd = t.TempDir()
			client := &fakeCodexTargetClient{createErr: tt.err}
			pipeline := newCodexTargetPipeline(t, t.TempDir(), client, targetBody, t.TempDir())
			_, err := pipeline.CreateTarget(context.Background(), targetTask(record))
			if err == nil {
				t.Fatal("create error not reported")
			}
			if got := errors.Is(err, handoffengine.ErrTargetUnavailable); got != tt.wantUnav {
				t.Fatalf("unavailable = %v, want %v: %v", got, tt.wantUnav, err)
			}
			var createErr *handoffengine.TargetCreateError
			if !errors.As(err, &createErr) || createErr.Proof != tt.wantProof {
				t.Fatalf("proof = %+v", err)
			}
		})
	}
}

func TestCodexTargetRejectsTranscriptWithoutInjection(t *testing.T) {
	workspace := t.TempDir()
	home := t.TempDir()
	sessionID := "0192dddd-bbbb-cccc-dddd-eeeeeeeeeeee"
	record := targetRecord()
	record.TargetAgent = "codex"
	record.TargetCwd = workspace
	path := writeCodexTranscript(t, home, sessionID, workspace, "另一个用户消息")
	client := &fakeCodexTargetClient{createResult: appserver.CreateResult{
		ThreadID: sessionID, NativePath: path, Recovered: true,
	}}
	pipeline := newCodexTargetPipeline(t, t.TempDir(), client, targetBody, home)
	_, err := pipeline.CreateTarget(context.Background(), targetTask(record))
	if err == nil || !strings.Contains(err.Error(), "首条用户消息不是注入消息") {
		t.Fatalf("wrong injection accepted: %v", err)
	}
}
