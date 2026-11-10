package handoffadapter_test

import (
	"context"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
)

// TestAgentAdaptersShareTargetInvariants runs the same contract against both
// Agent names. A new Agent must satisfy these before its native tests matter:
// the injection is the first user message, the receipt is written before the
// report, and a repeated attempt reuses the recorded thread.
func TestAgentAdaptersShareTargetInvariants(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			record := targetRecord()
			record.TargetAgent = agent
			message := handoff.InjectionMessage(record, targetBody)
			dataDir := t.TempDir()
			native := &fakeTargetNative{
				agent: agent,
				home:  "/home/" + agent,
				created: handoffadapter.CreatedSession{
					ThreadID:   "thread-" + agent,
					NativePath: "/home/" + agent + "/transcript.jsonl",
					TurnStatus: "completed", FirstTurnCompleted: true, Recovered: true,
				},
				read: creationFor(message),
			}
			pipeline := newTargetPipeline(t, dataDir, native, targetBody)
			creation, err := pipeline.CreateTarget(context.Background(), targetTask(record))
			if err != nil {
				t.Fatal(err)
			}
			if creation.InjectedMessage != message || !creation.Recovered {
				t.Fatalf("creation = %+v", creation)
			}
			if first, ok := handoff.FirstUserMessage(creation.Lines); !ok || first != message {
				t.Fatalf("first user message = %q", first)
			}
			receipt, found, err := (handoffadapter.ReceiptStore{DataDir: dataDir}).Load(record)
			if err != nil || !found || receipt.ThreadID != "thread-"+agent {
				t.Fatalf("receipt = %+v %v %v", receipt, found, err)
			}
			if _, err := pipeline.CreateTarget(context.Background(), targetTask(record)); err != nil {
				t.Fatalf("idempotent retry: %v", err)
			}
			if native.createCalls != 1 {
				t.Fatalf("native creation called %d times, want 1", native.createCalls)
			}
		})
	}
}
