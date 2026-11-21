package lineage

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const MaxLiveStatusBytes = 4096
const LiveStatusInterval = 30 * time.Second

type LiveChannelDiagnostic struct {
	Pending           string     `json:"pending"`
	SourceOffset      int64      `json:"sourceOffset"`
	AckOffset         int64      `json:"ackOffset"`
	Generation        int64      `json:"generation"`
	GenerationKnown   bool       `json:"generationKnown"`
	BaselineID        string     `json:"baselineId,omitempty"`
	LastAckObservedAt *time.Time `json:"lastAckObservedAt,omitempty"`
	ErrorCode         string     `json:"errorCode"`
}

type LiveStatusReport struct {
	Schema     string                `json:"schema"`
	Sequence   int64                 `json:"sequence"`
	ObservedAt time.Time             `json:"observedAt"`
	Projection LiveChannelDiagnostic `json:"projection"`
	Delta      LiveChannelDiagnostic `json:"delta"`
}

type LiveStatusRecord struct {
	LineageID  string           `json:"lineageId"`
	Claim      Claim            `json:"claim"`
	Report     LiveStatusReport `json:"report"`
	ReceivedAt time.Time        `json:"receivedAt"`
	Digest     string           `json:"-"`
}

type LiveStatusView struct {
	Status            string            `json:"status"`
	Report            *LiveStatusReport `json:"report,omitempty"`
	ReceivedAt        *time.Time        `json:"receivedAt,omitempty"`
	ProjectionHead    *LiveHead         `json:"projectionHead,omitempty"`
	DeltaHead         *LiveHead         `json:"deltaHead,omitempty"`
	ProjectionBacklog *int64            `json:"projectionBacklog,omitempty"`
	DeltaBacklog      *int64            `json:"deltaBacklog,omitempty"`
}

func validDiagnostic(c LiveChannelDiagnostic) bool {
	if c.SourceOffset < 0 || c.AckOffset < 0 || c.Generation < 0 || len(c.BaselineID) > 128 {
		return false
	}
	switch c.Pending {
	case "none", "unacknowledged", "baseline-required":
	default:
		return false
	}
	switch c.ErrorCode {
	case "none", "baseline_required", "budget", "budget_capacity", "quota", "receipt", "fenced", "source", "transport", "unknown":
	default:
		return false
	}
	return true
}

// Status has its own transaction path: no history/state mutation or lease refresh.
// Authorization precedes sequence replay checks; a receipt is never a capability.
func (s *Service) reportLiveStatus(ctx context.Context, c Caller, q Request) (Result, error) {
	if c.DeviceID == "" || c.Admin || c.DeviceID != q.Runtime.DeviceID || q.Diagnostic == nil {
		return Result{}, ErrForbidden
	}
	raw, err := json.Marshal(q)
	if err != nil || len(raw) > MaxLiveStatusBytes {
		return Result{}, ErrConflict
	}
	r := *q.Diagnostic
	if r.Schema != "live-status/v1" || r.Sequence < 1 || r.ObservedAt.IsZero() || !validDiagnostic(r.Projection) || !validDiagnostic(r.Delta) {
		return Result{}, ErrConflict
	}
	var result Result
	err = s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		now := s.now().UTC()
		if err := currentRuntime(tx, q.Runtime); err != nil {
			return err
		}
		state, err := tx.State(q.LineageID)
		if err != nil {
			return err
		}
		if !allowed(c, state.RepoKey) {
			return ErrForbidden
		}
		if state.Lease == nil || !now.Before(state.Lease.ExpiresAt) {
			return ErrFenced
		}
		if err = owns(&state, q); err != nil {
			return err
		}
		if _, err = boundCopy(tx, &state, q); err != nil {
			return err
		}
		for _, channel := range []LiveChannelDiagnostic{r.Projection, r.Delta} {
			if channel.BaselineID != "" {
				if _, ok := state.Checkpoints[channel.BaselineID]; !ok {
					return ErrConflict
				}
			}
			if channel.LastAckObservedAt != nil && channel.LastAckObservedAt.After(r.ObservedAt) {
				return ErrConflict
			}
		}
		if r.ObservedAt.After(now.Add(5 * time.Minute)) {
			return ErrConflict
		}
		digest := HashRequest(q)
		old, err := tx.LiveStatus(q.LineageID)
		if err != nil && !errors.Is(err, ErrMissing) {
			return err
		}
		if err == nil && old.Claim == q.Claim {
			if r.Sequence == old.Report.Sequence {
				if digest != old.Digest {
					return ErrConflict
				}
				result.Diagnostic = &old
				return nil
			}
			if r.Sequence < old.Report.Sequence || now.Before(old.ReceivedAt.Add(LiveStatusInterval)) {
				return ErrConflict
			}
		}
		record := LiveStatusRecord{LineageID: q.LineageID, Claim: q.Claim, Report: r, ReceivedAt: now, Digest: digest}
		if err = tx.PutLiveStatus(record); err != nil {
			return err
		}
		result.Diagnostic = &record
		return nil
	})
	return result, err
}

func (s *Service) LiveStatus(ctx context.Context, c Caller, id string) (LiveStatusView, error) {
	view := LiveStatusView{Status: "missing"}
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		state, err := tx.State(id)
		if err != nil {
			return err
		}
		if !allowed(c, state.RepoKey) {
			return ErrForbidden
		}
		if state.Lease == nil {
			return nil
		}
		rec, err := tx.LiveStatus(id)
		if err != nil && !errors.Is(err, ErrMissing) {
			return err
		}
		now := s.now().UTC()
		if err == nil && rec.Claim == state.Lease.Claim {
			view.Report = &rec.Report
			view.ReceivedAt = &rec.ReceivedAt
			view.Status = "current"
			if !now.Before(rec.ReceivedAt.Add(90*time.Second)) || rec.Report.ObservedAt.Before(now.Add(-5*time.Minute)) || !now.Before(state.Lease.ExpiresAt) {
				view.Status = "stale"
			}
			runtime, readErr := tx.Runtime(state.Lease.Runtime.DeviceID)
			if readErr != nil || runtime != state.Lease.Runtime {
				view.Status = "stale"
			}
		}
		for _, kind := range []string{KindProjection, KindDelta} {
			head, e := tx.LiveHead(id, state.Lease.CopyID, kind)
			if e != nil && !errors.Is(e, ErrMissing) {
				return e
			}
			if e == nil {
				if kind == KindProjection {
					view.ProjectionHead = &head
				} else {
					view.DeltaHead = &head
				}
			}
		}
		if view.Report != nil && view.Status == "current" {
			view.ProjectionBacklog = diagnosticBacklog(view.Report.Projection, view.ProjectionHead, true)
			view.DeltaBacklog = diagnosticBacklog(view.Report.Delta, view.DeltaHead, false)
		}
		return nil
	})
	return view, err
}

func diagnosticBacklog(c LiveChannelDiagnostic, h *LiveHead, projection bool) *int64 {
	if h == nil || c.SourceOffset < c.AckOffset || c.SourceOffset < h.Offset || c.AckOffset > h.Offset {
		return nil
	}
	if projection {
		if !c.GenerationKnown || c.Generation != h.Generation {
			return nil
		}
	} else if c.BaselineID == "" || c.BaselineID != h.BaselineCheckpointID {
		return nil
	}
	n := c.SourceOffset - h.Offset
	return &n
}
