package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

func diagnosticRequest(f *protocolFixture, claim lineage.Claim, sequence int64) lineage.Request {
	q := f.q("live.status.report", claim.Runtime)
	q.Claim = claim
	channel := lineage.LiveChannelDiagnostic{Pending: "none", SourceOffset: 100, AckOffset: 0, ErrorCode: "none"}
	q.Diagnostic = &lineage.LiveStatusReport{Schema: "live-status/v1", Sequence: sequence, ObservedAt: time.Unix(f.clock.Load(), 0), Projection: channel, Delta: channel}
	return q
}
func TestLiveStatusReportIdempotencyRateScopeAndAuthority(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	q := diagnosticRequest(f, claim, 1)
	before := f.state()
	got := f.apply(q).Diagnostic
	if got == nil {
		t.Fatal("missing status receipt")
	}
	f.clock.Add(10)
	retry := f.apply(q).Diagnostic
	if !retry.ReceivedAt.Equal(got.ReceivedAt) {
		t.Fatal("same sequence refreshed TTL")
	}
	q2 := diagnosticRequest(f, claim, 2)
	f.reject(q2, lineage.ErrConflict)
	f.clock.Add(20)
	f.apply(q2)
	f.reject(q, lineage.ErrConflict)
	view, err := f.svc.LiveStatus(context.Background(), actor(f.a), "x0")
	if err != nil || view.Status != "current" || view.Report.Sequence != 2 {
		t.Fatalf("view=%+v %v", view, err)
	}
	after := f.state()
	if after.HistoryHead != before.HistoryHead || after.Recoverable != before.Recoverable || after.Lease.ExpiresAt != before.Lease.ExpiresAt {
		t.Fatal("diagnostics changed execution authority")
	}
	_, err = f.svc.LiveStatus(context.Background(), lineage.Caller{Principal: "other", Repos: []string{"git:other"}}, "x0")
	if !errors.Is(err, lineage.ErrForbidden) {
		t.Fatal(err)
	}
	q3 := diagnosticRequest(f, claim, 3)
	if _, err = f.svc.Apply(context.Background(), lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}, q3); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatal("admin impersonated device")
	}
	f.clock.Add(91)
	view, err = f.svc.LiveStatus(context.Background(), actor(f.a), "x0")
	if err != nil || view.Status != "stale" {
		t.Fatalf("future sender time must not refresh: %+v %v", view, err)
	}
}
func TestLiveStatusOldObservationIsStaleDespiteNewReceipt(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	q := diagnosticRequest(f, claim, 1)
	q.Diagnostic.ObservedAt = q.Diagnostic.ObservedAt.Add(-10 * time.Minute)
	f.apply(q)
	view, err := f.svc.LiveStatus(context.Background(), actor(f.a), "x0")
	if err != nil || view.Status != "stale" || view.ProjectionBacklog != nil {
		t.Fatalf("old sample: %+v %v", view, err)
	}
}

func TestLiveStatusRejectsOldFenceInvalidEnumsAndOversize(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	q := diagnosticRequest(f, claim, 1)
	q.Diagnostic.Projection.ErrorCode = "C:/private/path"
	f.reject(q, lineage.ErrConflict)
	q = diagnosticRequest(f, claim, 1)
	q.Claim.Epoch++
	f.reject(q, lineage.ErrFenced)
	q = diagnosticRequest(f, claim, 1)
	q.Runtime.Generation++
	q.Claim.Runtime = q.Runtime
	f.reject(q, lineage.ErrFenced)
	q = diagnosticRequest(f, claim, 1)
	q.Lines = []string{string(make([]byte, 5000))}
	f.reject(q, lineage.ErrConflict)
}
