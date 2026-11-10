package runnerengine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// Only the exact static throttle text becomes the quota code. A wrapped copy,
// or the same text with extra detail attached, stays unknown.
func TestLiveDiagnosticMapsOnlyStaticThrottleTextToQuota(t *testing.T) {
	cases := []struct {
		name, message, code string
	}{
		{"static text", hubclient.ErrBlobThrottled.Error(), "quota"},
		{"typed error text", (&hubclient.BlobThrottleError{RetryAfter: 7 * time.Second}).Error(), "quota"},
		{"wrapped text", fmt.Errorf("upload: %w", hubclient.ErrBlobThrottled).Error(), "unknown"},
		{"text with native path", hubclient.ErrBlobThrottled.Error() + " /private/native-path", "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := diagnosticChannel(liveChannelStatus{Pending: "unacknowledged", Error: tc.message})
			if got.ErrorCode != tc.code || got.Pending != "unacknowledged" {
				t.Fatalf("diagnostic = %+v, want code %s", got, tc.code)
			}
		})
	}
}

// quotaHubFake is a Hub that answers diagnostics. When refuseQuota is set, it
// refuses any report that carries the quota code, as a Hub without the code does.
type quotaHubFake struct {
	calls       []lineage.Request
	refuseQuota bool
}

func (f *quotaHubFake) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	return lineage.Snapshot{}, nil
}

func (f *quotaHubFake) ProtocolAction(_ context.Context, _ string, q lineage.Request) (lineage.Result, error) {
	f.calls = append(f.calls, q)
	if f.refuseQuota && reportCarriesQuota(q) {
		return lineage.Result{}, lineage.ErrConflict
	}
	return lineage.Result{Diagnostic: &lineage.LiveStatusRecord{LineageID: q.LineageID, Claim: q.Claim, Report: *q.Diagnostic}}, nil
}

func reportCarriesQuota(q lineage.Request) bool {
	return q.Diagnostic != nil && (q.Diagnostic.Projection.ErrorCode == "quota" || q.Diagnostic.Delta.ErrorCode == "quota")
}

// quotaFixture is a lineage with a delta channel waiting on a throttled upload.
type quotaFixture struct {
	l      *LiveSync
	sender *quotaHubFake
	state  lineage.State
	path   string
}

func newQuotaFixture(t *testing.T) quotaFixture {
	t.Helper()
	sender := &quotaHubFake{}
	l := &LiveSync{dir: t.TempDir(), snapshots: sender}
	claim := lineage.Claim{LeaseID: "lease", Epoch: 1, CopyID: "copy", Runtime: lineage.Runtime{ID: "runtime", DeviceID: "device", Generation: 1}}
	state := lineage.State{ID: "quota-lineage", Lease: &lineage.Lease{Claim: claim}}
	status := liveStatus{Version: 1, Lineage: state.ID,
		Projection: liveChannelStatus{Pending: "none", SourceOffset: 10, AckOffset: 10},
		Delta:      liveChannelStatus{Pending: "unacknowledged", SourceOffset: 100, AckOffset: 40, Error: hubclient.ErrBlobThrottled.Error()}}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.statusPath(state.ID), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return quotaFixture{l: l, sender: sender, state: state, path: l.statusPath(state.ID) + ".outbox"}
}

func (f quotaFixture) statusBytes(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(f.l.statusPath(f.state.ID))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f quotaFixture) outbox(t *testing.T) diagnosticOutbox {
	t.Helper()
	return readQuotaOutbox(t, f.path)
}

func readQuotaOutbox(t *testing.T, path string) diagnosticOutbox {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out diagnosticOutbox
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func wireOf(t *testing.T, q lineage.Request) []byte {
	t.Helper()
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A Hub that never advertised the quota code receives the generic fixed code. The
// report is accepted, and local status is not changed.
func TestLiveQuotaWithoutHubCapabilityIsSentAsUnknown(t *testing.T) {
	f := newQuotaFixture(t)
	f.l.learnLiveCapabilities(lineage.Snapshot{Capabilities: []string{lineage.CapabilityLivePrefixFence}})
	before := f.statusBytes(t)
	f.l.reportDiagnostic(context.Background(), time.Now(), "token", f.state)
	if len(f.sender.calls) != 1 {
		t.Fatalf("calls = %d, want one report", len(f.sender.calls))
	}
	got := f.sender.calls[0].Diagnostic
	if got.Delta.ErrorCode != "unknown" || got.Projection.ErrorCode != "none" {
		t.Fatalf("report codes = projection %q delta %q, want none/unknown", got.Projection.ErrorCode, got.Delta.ErrorCode)
	}
	if reportCarriesQuota(f.sender.calls[0]) {
		t.Fatal("quota code reached a Hub without the capability")
	}
	if f.outbox(t).Pending != nil {
		t.Fatal("accepted report stayed pending")
	}
	if !bytes.Equal(before, f.statusBytes(t)) {
		t.Fatal("reporting changed local status")
	}
}

// A Hub that advertised the code receives it unchanged.
func TestLiveQuotaWithHubCapabilityIsSentAsQuota(t *testing.T) {
	f := newQuotaFixture(t)
	f.l.learnLiveCapabilities(lineage.Snapshot{Capabilities: []string{lineage.CapabilityLiveQuotaStatus}})
	f.l.reportDiagnostic(context.Background(), time.Now(), "token", f.state)
	if len(f.sender.calls) != 1 || f.sender.calls[0].Diagnostic.Delta.ErrorCode != "quota" {
		t.Fatalf("advertised report = %+v", f.sender.calls)
	}
}

// A refused quota report stays pending. A retry resends the same request bytes, and
// local status is untouched until a Hub accepts the report.
func TestLiveQuotaRefusedReportStaysPendingAndReplaysExactly(t *testing.T) {
	f := newQuotaFixture(t)
	f.l.learnLiveCapabilities(lineage.Snapshot{Capabilities: []string{lineage.CapabilityLiveQuotaStatus}})
	f.sender.refuseQuota = true
	statusBefore := f.statusBytes(t)
	now := time.Now()
	f.l.reportDiagnostic(context.Background(), now, "token", f.state)
	pending := f.outbox(t).Pending
	if pending == nil || pending.RequestID != f.sender.calls[0].RequestID {
		t.Fatalf("refused report was not kept pending: %+v", pending)
	}
	f.l.reportDiagnostic(context.Background(), now.Add(lineage.LiveStatusInterval), "token", f.state)
	if len(f.sender.calls) != 2 || !bytes.Equal(wireOf(t, f.sender.calls[0]), wireOf(t, f.sender.calls[1])) {
		t.Fatal("retry did not replay the pending request byte for byte")
	}
	if !bytes.Equal(statusBefore, f.statusBytes(t)) {
		t.Fatal("refused report changed local status")
	}
	f.sender.refuseQuota = false
	f.l.reportDiagnostic(context.Background(), now.Add(2*lineage.LiveStatusInterval), "token", f.state)
	if f.outbox(t).Pending != nil {
		t.Fatal("accepted replay did not clear the pending report")
	}
}

// Capability is learned per snapshot. When it disappears, a pending quota report
// is still replayed exactly, with its code and sequence. Only a NEW report is downgraded.
func TestLivePendingQuotaReplaysExactlyAfterCapabilityDrops(t *testing.T) {
	f := newQuotaFixture(t)
	f.l.learnLiveCapabilities(lineage.Snapshot{Capabilities: []string{lineage.CapabilityLiveQuotaStatus}})
	f.sender.refuseQuota = true
	now := time.Now()
	f.l.reportDiagnostic(context.Background(), now, "token", f.state)
	original := wireOf(t, f.sender.calls[0])

	f.l.learnLiveCapabilities(lineage.Snapshot{Capabilities: []string{lineage.CapabilityLivePrefixFence}})
	f.l.reportDiagnostic(context.Background(), now.Add(lineage.LiveStatusInterval), "token", f.state)
	if len(f.sender.calls) != 2 || !bytes.Equal(original, wireOf(t, f.sender.calls[1])) {
		t.Fatal("pending quota report was rewritten after the capability dropped")
	}
	if !reportCarriesQuota(f.sender.calls[1]) {
		t.Fatal("held pending report lost its original code")
	}

	f.sender.refuseQuota = false
	f.l.reportDiagnostic(context.Background(), now.Add(2*lineage.LiveStatusInterval), "token", f.state)
	if f.outbox(t).Pending != nil {
		t.Fatal("held report was not acknowledged")
	}
	f.l.reportDiagnostic(context.Background(), now.Add(3*lineage.LiveStatusInterval), "token", f.state)
	last := f.sender.calls[len(f.sender.calls)-1]
	if last.Diagnostic.Sequence != 2 || reportCarriesQuota(last) || last.Diagnostic.Delta.ErrorCode != "unknown" {
		t.Fatalf("new report after the drop = %+v, want sequence 2 and unknown", last.Diagnostic)
	}
}

// The quota code travels only on a verified channel: a status change without an
// advancing ACK keeps it, and an ACK clears it.
func TestLiveQuotaStaysPendingUntilACKThenClears(t *testing.T) {
	l := &LiveSync{dir: t.TempDir()}
	id := "quota-status"
	now := time.Now()
	throttled := &hubclient.BlobThrottleError{RetryAfter: time.Minute}
	l.recordLiveStatus(id, now, 100, liveChannelStatus{}, liveChannelStatus{}, nil, throttled)
	s := statusFor(t, l, id)
	if s.Delta.Error != hubclient.ErrBlobThrottled.Error() || s.Delta.LastAck != nil {
		t.Fatalf("throttle wait status = %+v", s.Delta)
	}
	if got := diagnosticChannel(s.Delta).ErrorCode; got != "quota" {
		t.Fatalf("wire code = %q, want quota", got)
	}

	l.recordLiveStatus(id, now.Add(time.Minute), 100, liveChannelStatus{}, liveChannelStatus{}, nil, nil)
	s = statusFor(t, l, id)
	if s.Delta.Error != hubclient.ErrBlobThrottled.Error() {
		t.Fatalf("successful request without ACK cleared quota: %+v", s.Delta)
	}

	if err := (livesync.LedgerStore{Dir: l.dir}).Save(id, livesync.Ledger{Offset: 100, LivePublished: "new"}); err != nil {
		t.Fatal(err)
	}
	l.recordLiveStatus(id, now.Add(2*time.Minute), 100, liveChannelStatus{}, liveChannelStatus{}, nil, nil)
	s = statusFor(t, l, id)
	if s.Delta.Error != "" || s.Delta.LastAck == nil || diagnosticChannel(s.Delta).ErrorCode != "none" {
		t.Fatalf("ACK did not clear quota: %+v", s.Delta)
	}
}
