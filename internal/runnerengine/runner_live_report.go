package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"reflect"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

type diagnosticSender interface {
	ProtocolAction(context.Context, string, lineage.Request) (lineage.Result, error)
}
type diagnosticOutbox struct {
	Claim       lineage.Claim    `json:"claim"`
	Sequence    int64            `json:"sequence"`
	LastAttempt time.Time        `json:"lastAttempt"`
	Pending     *lineage.Request `json:"pending,omitempty"`
}

func diagnosticChannel(c liveChannelStatus) lineage.LiveChannelDiagnostic {
	code := "none"
	if c.Error != "" {
		code = "unknown"
	}
	// Raw errors can contain native paths or command arguments. Only explicit
	// known local conditions cross the wire; everything else is a fixed code.
	if c.Error == ErrNeedBaseline.Error() {
		code = "baseline_required"
	}
	if c.Error == ErrLiveBudget.Error() {
		code = "budget"
	}
	if c.Error == livesync.ErrBudgetRequestTooLarge.Error() {
		code = "budget_capacity"
	}
	// Only the static throttle text maps to quota. A wrapped or augmented copy stays unknown.
	if c.Error == hubclient.ErrBlobThrottled.Error() {
		code = "quota"
	}
	return lineage.LiveChannelDiagnostic{Pending: c.Pending, SourceOffset: c.SourceOffset, AckOffset: c.AckOffset, Generation: c.Generation, GenerationKnown: c.GenerationKnown, BaselineID: c.BaselineID, LastAckObservedAt: c.LastAck, ErrorCode: code}
}

// quotaStatusAdvertised reads the capability learned from the latest snapshot.
// Before any snapshot, the answer is no, so the safe fixed code is used.
func (l *LiveSync) quotaStatusAdvertised() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.liveQuotaStatus
}

// downgradeQuotaCode turns the quota code into the generic fixed code for a Hub
// that did not advertise it. Every other field is kept as it was.
func downgradeQuotaCode(c lineage.LiveChannelDiagnostic) lineage.LiveChannelDiagnostic {
	if c.ErrorCode == "quota" {
		c.ErrorCode = "unknown"
	}
	return c
}

// One durable pending request per lineage/fence, rate-limited even when state
// changes. Diagnostic failures are independent from upload ACK and byte budget.
func (l *LiveSync) reportDiagnostic(ctx context.Context, now time.Time, token string, s lineage.State) {
	sender, ok := l.snapshots.(diagnosticSender)
	if !ok || s.Lease == nil {
		return
	}
	status, err := l.loadLiveStatus(s.ID)
	if err != nil {
		return
	}
	path := l.statusPath(s.ID) + ".outbox"
	var out diagnosticOutbox
	raw, err := os.ReadFile(path)
	if err == nil {
		if json.Unmarshal(raw, &out) != nil {
			return
		}
	} else if !os.IsNotExist(err) {
		return
	}
	if out.Claim != s.Lease.Claim {
		out = diagnosticOutbox{Claim: s.Lease.Claim}
	}
	if !out.LastAttempt.IsZero() && now.Before(out.LastAttempt.Add(lineage.LiveStatusInterval)) {
		return
	}
	if out.Pending == nil {
		out.Sequence++
		projection, delta := diagnosticChannel(status.Projection), diagnosticChannel(status.Delta)
		// Only a NEW report is downgraded. A pending outbox is replayed byte for
		// byte, even when it was created before the Hub advertised the code.
		if !l.quotaStatusAdvertised() {
			projection, delta = downgradeQuotaCode(projection), downgradeQuotaCode(delta)
		}
		out.Pending = &lineage.Request{Version: lineage.Version, Action: "live.status.report", RequestID: newRequestID(), LineageID: s.ID, Runtime: s.Lease.Runtime, Copy: lineage.Copy{ID: s.Lease.CopyID}, Claim: s.Lease.Claim, Diagnostic: &lineage.LiveStatusReport{Schema: "live-status/v1", Sequence: out.Sequence, ObservedAt: now.UTC(), Projection: projection, Delta: delta}}
	}
	wire, err := json.Marshal(out.Pending)
	if err != nil || len(wire) > lineage.MaxLiveStatusBytes {
		return
	}
	out.LastAttempt = now.UTC()
	save := func() error {
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return atomicfile.Write(path, raw)
	}
	if err = save(); err != nil {
		log.Printf("live diagnostic outbox write failed (%s)", s.ID)
		return
	}
	result, err := sender.ProtocolAction(ctx, token, *out.Pending)
	if err != nil {
		if errors.Is(err, lineage.ErrFenced) {
			out.Pending = nil
			_ = save()
		}
		log.Printf("live diagnostic report retry pending (%s)", s.ID)
		return
	}
	if result.Diagnostic == nil || result.Diagnostic.LineageID != s.ID || result.Diagnostic.Claim != out.Claim || !reflect.DeepEqual(result.Diagnostic.Report, *out.Pending.Diagnostic) {
		return
	}
	out.Pending = nil
	if err = save(); err != nil {
		log.Printf("live diagnostic outbox ACK save failed (%s)", s.ID)
	}
}
