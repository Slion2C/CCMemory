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
