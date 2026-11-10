package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

type fakeApprovalAdapter struct {
	prompts []sessions.ApprovalRequest
	applied map[string]string
	// applyCount proves the action is delivered at most once.
	applyCount int
	consume    bool
	code       string
	// pendingErr fails the listing; applyErr fails only the delivery.
	pendingErr error
	applyErr   error
}

func (f *fakeApprovalAdapter) Pending(context.Context, string) ([]sessions.ApprovalRequest, error) {
	return f.prompts, f.pendingErr
}

func (f *fakeApprovalAdapter) Apply(_ context.Context, id, decision string) (bool, string, error) {
	if f.applied == nil {
		f.applied = map[string]string{}
	}
	f.applied[id] = decision
	f.applyCount++
	if f.applyErr != nil {
		return false, "", f.applyErr
	}
	return f.consume, f.code, nil
}

type fakeApprovalTransport struct {
	created   []sessions.ApprovalRequest
	confirmed map[string]string
	decisions []sessions.ApprovalRequest
	// confirmFailures makes the first N confirmations fail, as a lost response
	// would, without the Hub recording anything.
	confirmFailures int
}

func (f *fakeApprovalTransport) CreateApproval(_ context.Context, _ string, key string, request sessions.ApprovalRequest) (sessions.ApprovalRequest, error) {
	if request.SessionKey != key {
		return sessions.ApprovalRequest{}, sessions.ErrApprovalConflict
	}
	f.created = append(f.created, request)
	return request, nil
}

func (f *fakeApprovalTransport) ListApprovals(context.Context, string, string) ([]sessions.ApprovalRequest, error) {
	return f.decisions, nil
}

func (f *fakeApprovalTransport) ConfirmApproval(_ context.Context, _ string, _ string, id, decision string, consumed bool, code string) (sessions.ApprovalRequest, error) {
	if f.confirmFailures > 0 {
		f.confirmFailures--
		return sessions.ApprovalRequest{}, errors.New("confirmation lost")
	}
	if f.confirmed == nil {
		f.confirmed = map[string]string{}
	}
	f.confirmed[id] = decision
	if !consumed {
		f.confirmed[id] = decision + "/unconfirmed:" + code
	}
	return sessions.ApprovalRequest{}, nil
}

func approvalRunner(t *testing.T) (*ProtocolRunner, lineage.Snapshot) {
	t.Helper()
	rt := lineage.Runtime{DeviceID: "dev", ID: "rt", MachineID: "machine", Generation: 1}
	run := lineage.Run{ID: "run-1", Runtime: rt, CopyID: "copy-1", State: "running"}
	state := lineage.State{ID: "session-1", HistoryHead: lineage.EmptyHead(), CurrentRun: run.ID, Runs: map[string]lineage.Run{run.ID: run}}
	return &ProtocolRunner{device: "dev", runtime: rt}, lineage.Snapshot{States: []lineage.State{state}}
}

func testPrompt() sessions.ApprovalRequest {
	return sessions.ApprovalRequest{
		ID: "approval-1", Revision: 1, Action: "command", Title: "运行 npm test",
		Detail: "npm test", Options: []string{sessions.DecisionAllowOnce, sessions.DecisionDeny},
		ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
	}
}

// A confirmation that fails after the Agent already acted must be retried as a
// confirmation. Replaying the action could answer a later prompt.
func TestSyncApprovalsNeverAppliesTheSameDecisionTwice(t *testing.T) {
	p, snap := approvalRunner(t)
	transport := &fakeApprovalTransport{
		decisions: []sessions.ApprovalRequest{{
			ID: "approval-1", SessionKey: "session-1", RunID: "run-1", Revision: 1,
			State: sessions.ApprovalDecided, Decision: sessions.DecisionAllowOnce,
		}},
		confirmFailures: 1,
	}
	adapter := &fakeApprovalAdapter{consume: true}
	p.Approvals, p.ApprovalAdapter = transport, adapter

	// First pass: the Agent is answered, but the confirmation is lost.
	if err := p.syncApprovals(context.Background(), "token", snap); err == nil {
		t.Fatal("a lost confirmation was reported as success")
	}
	if adapter.applyCount != 1 {
		t.Fatalf("apply count = %d, want 1", adapter.applyCount)
	}

	// Second pass: only the confirmation is retried.
	if err := p.syncApprovals(context.Background(), "token", snap); err != nil {
		t.Fatal(err)
	}
	if adapter.applyCount != 1 {
		t.Fatalf("the decision was applied twice: count = %d", adapter.applyCount)
	}
	if transport.confirmed["approval-1"] != sessions.DecisionAllowOnce {
		t.Fatalf("confirmation was not retried: %+v", transport.confirmed)
	}
}

func TestSyncApprovalsPublishesAndConfirms(t *testing.T) {
	p, snap := approvalRunner(t)
	transport := &fakeApprovalTransport{decisions: []sessions.ApprovalRequest{{
		ID: "approval-1", SessionKey: "session-1", RunID: "run-1", Revision: 1,
		State: sessions.ApprovalDecided, Decision: sessions.DecisionAllowOnce,
	}}}
	adapter := &fakeApprovalAdapter{prompts: []sessions.ApprovalRequest{testPrompt()}, consume: true}
	p.Approvals, p.ApprovalAdapter = transport, adapter
	if err := p.syncApprovals(context.Background(), "token", snap); err != nil {
		t.Fatal(err)
	}
	if len(transport.created) != 1 {
		t.Fatalf("created = %+v", transport.created)
	}
	created := transport.created[0]
	if created.SessionKey != "session-1" || created.RunID != "run-1" || created.DeviceID != "dev" || created.RuntimeID != "rt" {
		t.Fatalf("published identity = %+v", created)
	}
	if adapter.applied["approval-1"] != sessions.DecisionAllowOnce {
		t.Fatalf("decision not applied: %+v", adapter.applied)
	}
	if transport.confirmed["approval-1"] != sessions.DecisionAllowOnce {
		t.Fatalf("confirmation = %+v", transport.confirmed)
	}
}

func TestSyncApprovalsRecordsUnknownProviderOutcome(t *testing.T) {
	p, snap := approvalRunner(t)
	transport := &fakeApprovalTransport{decisions: []sessions.ApprovalRequest{{
		ID: "approval-1", SessionKey: "session-1", RunID: "run-1", Revision: 1,
		State: sessions.ApprovalDecided, Decision: sessions.DecisionDeny,
	}}}
	// The adapter fails, so the Agent may or may not have acted.
	adapter := &fakeApprovalAdapter{applyErr: errors.New("bridge unavailable")}
	p.Approvals, p.ApprovalAdapter = transport, adapter
	if err := p.syncApprovals(context.Background(), "token", snap); err != nil {
		t.Fatal(err)
	}
	got := transport.confirmed["approval-1"]
	if got != "deny/unconfirmed:provider-error" {
		t.Fatalf("unknown outcome was not recorded honestly: %q", got)
	}
}

func TestSyncApprovalsSkipsInactiveRuns(t *testing.T) {
	p, snap := approvalRunner(t)
	state := snap.States[0]
	run := state.Runs["run-1"]
	run.State = "stopped"
	state.Runs[run.ID] = run
	transport := &fakeApprovalTransport{}
	adapter := &fakeApprovalAdapter{prompts: []sessions.ApprovalRequest{testPrompt()}}
	p.Approvals, p.ApprovalAdapter = transport, adapter
	if err := p.syncApprovals(context.Background(), "token", snap); err != nil {
		t.Fatal(err)
	}
	if len(transport.created) != 0 {
		t.Fatalf("a stopped Run published a prompt: %+v", transport.created)
	}
}

func TestSyncApprovalsIsInertWithoutAdapter(t *testing.T) {
	p, snap := approvalRunner(t)
	transport := &fakeApprovalTransport{}
	p.Approvals = transport
	if err := p.syncApprovals(context.Background(), "token", snap); err != nil {
		t.Fatal(err)
	}
	if len(transport.created) != 0 {
		t.Fatal("a Runner without an adapter created an approval")
	}
}
