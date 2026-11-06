package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

const toolSecret = "TOOL-STDOUT-SECRET"

func TestStoppedRunFlushesDeferredHistoryBeforeReleasingLease(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	ctx := context.Background()
	process := &protocolProcess{}
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{Process: process, Handle: "native"}, nil
	}
	p.StoppedHistory = func(context.Context, runner.ProtocolReceipt) (lineage.Transcript, error) {
		raw, err := os.ReadFile(file)
		if err != nil {
			return lineage.Transcript{}, err
		}
		return lineage.ReadTranscript(ctx, strings.NewReader(string(raw)), claude.Transcript{})
	}
	reserveProtocol(t, rec.inner, id, "stop-tail")
	if err := p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	appendToolRecord(t, file)
	process.exitError = "finished"
	if err := p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	s := snapshotState(t, rec.inner, id)
	if s.Runs["stop-tail"].State != "stopped" || s.HistoryHead.Records != 2 || s.Runs["stop-tail"].Evidence.FinalHistory != s.HistoryHead {
		t.Fatalf("stop acknowledged without final history: %+v", s)
	}
}

// recordingTransport wraps the in-process Hub protocol and records every action
// the Runner sends. A test can drop the ACK of the next history.batch.
type recordingTransport struct {
	inner            *protocolTransport
	actions          []lineage.Request
	loseNextBatchAck bool
}

func (r *recordingTransport) ProtocolAction(ctx context.Context, token string, q lineage.Request) (lineage.Result, error) {
	r.actions = append(r.actions, q)
	res, err := r.inner.ProtocolAction(ctx, token, q)
	if err == nil && q.Action == "history.batch" && r.loseNextBatchAck {
		r.loseNextBatchAck = false
		return lineage.Result{}, errors.New("lost committed response")
	}
	return res, err
}

func (r *recordingTransport) ProtocolSnapshot(ctx context.Context, token string) (lineage.Snapshot, error) {
	return r.inner.ProtocolSnapshot(ctx, token)
}

func (r *recordingTransport) ProtocolHistory(ctx context.Context, token, id string, after int64) (lineage.HistoryPage, error) {
	return r.inner.ProtocolHistory(ctx, token, id, after)
}

// bodyBatches returns the history.batch requests that carry the tool secret.
func (r *recordingTransport) bodyBatches() []lineage.Request {
	var out []lineage.Request
	for _, q := range r.actions {
		if q.Action != "history.batch" {
			continue
		}
		raw, _ := json.Marshal(q)
		if strings.Contains(string(raw), toolSecret) {
			out = append(out, q)
		}
	}
	return out
}

// appendToolRecord writes a Claude tool result that carries the secret.
func appendToolRecord(t *testing.T, file string) {
	t.Helper()
	line := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + toolSecret + `"}]}}` + "\n"
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
}

// sessionFile returns the native file path used by protocolSetup.
func sessionFile(t *testing.T, p *runner.ProtocolRunner) string {
	t.Helper()
	items, _, err := p.Source.Snapshot(context.Background(), "a")
	if err != nil || len(items) == 0 {
		t.Fatalf("snapshot: %v", err)
	}
	return items[0].File
}

// deferredSetup returns a session whose Step already synced the first user line,
// with DeferBodies on and a recording transport in place.
func deferredSetup(t *testing.T) (*runner.ProtocolRunner, *recordingTransport, string, string) {
	t.Helper()
	p, inner, id := protocolSetup(t)
	rec := &recordingTransport{inner: inner}
	p.Transport = rec
	p.DeferBodies = true
	return p, rec, id, sessionFile(t, p)
}

func snapshotState(t *testing.T, transport *protocolTransport, id string) lineage.State {
	t.Helper()
	s, err := transport.service.Get(context.Background(), protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestDeferredStepNeverSendsToolBodies drives the real Step against the Hub engine.
// A tool result is written. Step must not send it, and the lease stays current.
func TestDeferredStepNeverSendsToolBodies(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	before := snapshotState(t, rec.inner, id)
	appendToolRecord(t, file)
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.bodyBatches()); n != 0 {
		t.Fatalf("Step sent %d batches carrying tool output before any flush", n)
	}
	for _, q := range rec.actions {
		if len(q.Lines) != 0 {
			t.Fatalf("metadata action %s carried %d record bodies", q.Action, len(q.Lines))
		}
	}
	after := snapshotState(t, rec.inner, id)
	if after.Lease == nil || after.Lease.Mode != "observed" || after.HistoryHead != before.HistoryHead {
		t.Fatalf("lease must stay current while the canonical head waits: before=%+v after=%+v", before.HistoryHead, after.HistoryHead)
	}
}

// TestControlStepSendsBodiesWithoutDeferral is the control for the test above.
// Without DeferBodies the same Step does send the tool body, so the absence of
// bodies in the deferred test is caused by deferral, not by a missed observation.
func TestControlStepSendsBodiesWithoutDeferral(t *testing.T) {
	p, inner, id := protocolSetup(t)
	defer p.Close()
	rec := &recordingTransport{inner: inner}
	p.Transport = rec
	appendToolRecord(t, sessionFile(t, p))
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	_ = id
	if n := len(rec.bodyBatches()); n == 0 {
		t.Fatal("control: an undeferred Step must send the tool body, or the deferral test proves nothing")
	}
}

// TestFlushCanonicalSendsTailChargedAndInChain sends the deferred tail. The
// head reaches the local tail, the bytes are charged, and each batch is linked.
func TestFlushCanonicalSendsTailChargedAndInChain(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendToolRecord(t, file)
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	s := snapshotState(t, rec.inner, id)
	scan := readScan(t, file)
	var charged int64
	charge := func(n int64) error { charged += n; return nil }
	if err := p.FlushCanonical(context.Background(), "token", s.Lease.Runtime, &s, lineage.Copy{ID: s.Lease.CopyID}, scan, charge, nil); err != nil {
		t.Fatal(err)
	}
	local := scan.Heads[len(scan.Heads)-1]
	if s.HistoryHead != local {
		t.Fatalf("head %+v != local %+v", s.HistoryHead, local)
	}
	if len(rec.bodyBatches()) == 0 {
		t.Fatal("the deferred tail must be sent by the flush")
	}
	if charged == 0 {
		t.Fatal("flushed bytes must be charged to the budget")
	}
	prev := lineage.Head{}
	for _, q := range rec.actions {
		if q.Action != "history.batch" {
			continue
		}
		if q.ExpectedHead != prev && prev != (lineage.Head{}) {
			t.Fatalf("batch expectedHead %+v does not chain from %+v", q.ExpectedHead, prev)
		}
		prev = q.ResultingHead
	}
}

// TestFlushCanonicalLostAckRetriesSameBatch drops the first ACK. The retry must
// use the same batch ID, and the head must advance exactly once.
func TestFlushCanonicalLostAckRetriesSameBatch(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendToolRecord(t, file)
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	s := snapshotState(t, rec.inner, id)
	scan := readScan(t, file)
	cp := lineage.Copy{ID: s.Lease.CopyID}
	rec.loseNextBatchAck = true
	if err := p.FlushCanonical(context.Background(), "token", s.Lease.Runtime, &s, cp, scan, nil, nil); err == nil {
		t.Fatal("a lost ACK must surface as an error")
	}
	if err := p.FlushCanonical(context.Background(), "token", s.Lease.Runtime, &s, cp, scan, nil, nil); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, q := range rec.actions {
		if q.Action == "history.batch" {
			ids = append(ids, q.BatchID)
		}
	}
	if len(ids) < 2 || ids[0] != ids[1] {
		t.Fatalf("retry must reuse the batch ID: %v", ids)
	}
	if s.HistoryHead != scan.Heads[len(scan.Heads)-1] {
		t.Fatal("head must reach the local tail exactly once")
	}
}

// TestFlushCanonicalRefusedBudgetSendsNothing refuses the charge. Nothing may
// be sent, and the head must not move.
func TestFlushCanonicalRefusedBudgetSendsNothing(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendToolRecord(t, file)
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	s := snapshotState(t, rec.inner, id)
	before := s.HistoryHead
	errBudget := errors.New("budget exhausted")
	err := p.FlushCanonical(context.Background(), "token", s.Lease.Runtime, &s, lineage.Copy{ID: s.Lease.CopyID}, readScan(t, file), func(int64) error { return errBudget }, nil)
	if !errors.Is(err, errBudget) {
		t.Fatalf("want the budget error, got %v", err)
	}
	if n := len(rec.bodyBatches()); n != 0 || s.HistoryHead != before {
		t.Fatalf("a refused budget must send nothing: sent=%d head moved=%v", n, s.HistoryHead != before)
	}
}

// TestFlushCanonicalRejectsOldRuntime refuses a flush made for another runtime
// generation, so an old authority cannot use the new lease.
func TestFlushCanonicalRejectsOldRuntime(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	appendToolRecord(t, file)
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	s := snapshotState(t, rec.inner, id)
	old := s.Lease.Runtime
	old.Generation++
	err := p.FlushCanonical(context.Background(), "token", old, &s, lineage.Copy{ID: s.Lease.CopyID}, readScan(t, file), nil, nil)
	if !errors.Is(err, lineage.ErrFenced) || len(rec.bodyBatches()) != 0 {
		t.Fatalf("old runtime must be fenced without sending: %v", err)
	}
}

func readScan(t *testing.T, file string) lineage.Transcript {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scan, err := lineage.ReadTranscript(context.Background(), f, claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	return scan
}
