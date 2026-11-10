package sessions

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// Structured approvals are the phone half of a permission prompt. The Agent still
// owns the decision surface: this package only carries one bounded, immutable
// request to the Hub, records exactly one human decision, and reports whether the
// Agent actually consumed it. Nothing here approves without the provider
// acknowledging the exact request.

// Approval states. pending is the only state a request is created in.
const (
	ApprovalPending   = "pending"
	ApprovalDecided   = "decided"
	ApprovalConfirmed = "confirmed"
	ApprovalExpired   = "expired"
	ApprovalCancelled = "cancelled"
	ApprovalUnknown   = "unknown"
)

// Approval decisions a phone may submit.
const (
	DecisionAllowOnce = "allow_once"
	DecisionDeny      = "deny"
)

// Approval bounds. A prompt that cannot be shown safely inside these limits is
// answered in the terminal instead of being truncated into a misleading card.
const (
	MaxApprovalTitle   = 200
	MaxApprovalDetail  = 64 << 10
	MaxApprovalReason  = 1024
	MaxApprovalOptions = 8
	MaxApprovalPerRun  = 16
	ApprovalLifetime   = 10 * time.Minute
)

var (
	// ErrApprovalConflict means the request is no longer pending, or the caller's
	// view of it changed. Retrying the same body cannot fix it.
	ErrApprovalConflict = errors.New("approval_conflict")
	// ErrApprovalExpired means the prompt is past its deadline.
	ErrApprovalExpired = errors.New("approval_expired")
	// ErrApprovalInvalid means the request cannot be represented safely.
	ErrApprovalInvalid = errors.New("approval_invalid")
	// ErrApprovalForbidden means the caller may not answer this request.
	ErrApprovalForbidden = errors.New("approval_forbidden")
	// ErrApprovalMissing means the prompt does not exist.
	ErrApprovalMissing = errors.New("approval_not_found")
)

// ApprovalRequest is one pending Agent permission prompt.
type ApprovalRequest struct {
	ID          string     `json:"id"`
	SessionKey  string     `json:"sessionKey"`
	RunID       string     `json:"runId"`
	DeviceID    string     `json:"deviceId"`
	RuntimeID   string     `json:"runtimeId"`
	Revision    int64      `json:"revision"`
	Action      string     `json:"action"`
	Title       string     `json:"title"`
	Detail      string     `json:"detail,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	Options     []string   `json:"options"`
	Digest      string     `json:"digest"`
	CreatedAt   time.Time  `json:"createdAt"`
	ExpiresAt   time.Time  `json:"expiresAt"`
	State       string     `json:"state"`
	Decision    string     `json:"decision,omitempty"`
	DecidedBy   string     `json:"decidedBy,omitempty"`
	DecidedAt   *time.Time `json:"decidedAt,omitempty"`
	ConfirmedAt *time.Time `json:"confirmedAt,omitempty"`
	ErrorCode   string     `json:"errorCode,omitempty"`
}

// ApprovalView is what a phone sees: the request plus the derived state. It is
// the same record; the alias keeps the wire name explicit.
type ApprovalView = ApprovalRequest

func validApprovalDecision(decision string) bool {
	switch decision {
	case DecisionAllowOnce, DecisionDeny:
		return true
	}
	return false
}

// ApprovalDigest binds one decision to the exact prompt it answers. The Hub and
// the Runner recompute it, so a decision captured for another command cannot be
// replayed against a later prompt even inside the same Run.
func ApprovalDigest(r ApprovalRequest) (string, error) {
	return approvalDigest(r)
}

// approvalDigest binds one decision to the exact prompt it answers. The Hub
// recomputes it, so a decision captured for another command cannot be replayed
// against a later prompt even inside the same Run.
func approvalDigest(r ApprovalRequest) (string, error) {
	payload, err := json.Marshal(struct {
		SessionKey string    `json:"sessionKey"`
		RunID      string    `json:"runId"`
		Revision   int64     `json:"revision"`
		Action     string    `json:"action"`
		Title      string    `json:"title"`
		Detail     string    `json:"detail"`
		Reason     string    `json:"reason"`
		Options    []string  `json:"options"`
		ExpiresAt  time.Time `json:"expiresAt"`
	}{r.SessionKey, r.RunID, r.Revision, r.Action, r.Title, r.Detail, r.Reason, r.Options, r.ExpiresAt})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// ValidateApprovalRequest checks a new request. It is applied to bytes that
// crossed a process boundary, so it treats every field as untrusted.
func ValidateApprovalRequest(r ApprovalRequest, now time.Time) error {
	switch {
	case len(r.ID) == 0 || len(r.ID) > 128:
		return ErrApprovalInvalid
	case len(r.SessionKey) == 0 || len(r.SessionKey) > 256:
		return ErrApprovalInvalid
	case len(r.RunID) == 0 || len(r.RunID) > 128:
		return ErrApprovalInvalid
	case len(r.DeviceID) == 0 || len(r.DeviceID) > 256:
		return ErrApprovalInvalid
	case r.Revision < 1:
		return ErrApprovalInvalid
	case r.Action == "" || len(r.Action) > 64:
		return ErrApprovalInvalid
	case r.Title == "" || len(r.Title) > MaxApprovalTitle:
		return ErrApprovalInvalid
	case len(r.Detail) > MaxApprovalDetail || len(r.Reason) > MaxApprovalReason:
		return ErrApprovalInvalid
	case len(r.Options) == 0 || len(r.Options) > MaxApprovalOptions:
		return ErrApprovalInvalid
	case r.State != "" && r.State != ApprovalPending:
		return ErrApprovalInvalid
	case r.Decision != "" || r.DecidedBy != "" || r.DecidedAt != nil:
		return ErrApprovalInvalid
	}
	for _, option := range r.Options {
		if !validApprovalDecision(option) {
			return ErrApprovalInvalid
		}
	}
	if r.ExpiresAt.IsZero() || !r.ExpiresAt.After(now) {
		return ErrApprovalInvalid
	}
	return nil
}

// CanApprove reports whether this principal may answer the request. The device
// that owns the Run cannot approve its own prompt: that would let a compromised
// Runner silence the check it exists to provide.
func CanApprove(r ApprovalRequest, principalApprover bool, devices *ApprovalDevices) error {
	if principalApprover {
		return nil
	}
	if devices == nil || devices.DeviceID == "" || devices.DeviceID == r.DeviceID {
		return ErrApprovalForbidden
	}
	return nil
}

// ApprovalDevices is the device identity of a non-admin approver.
type ApprovalDevices struct{ DeviceID string }

// ApprovalDecide applies one decision. It is idempotent for the same decision and
// conflicting for any other, so a retried POST cannot flip a recorded answer.
func ApprovalDecide(r *ApprovalRequest, revision int64, decision, by string, now time.Time) error {
	if r.State == ApprovalExpired || !now.Before(r.ExpiresAt) {
		return ErrApprovalExpired
	}
	// The revision binds the answer to the exact prompt the caller saw, so it is
	// checked before the idempotent return: a repeated decision that names another
	// revision did not answer this prompt.
	if revision != r.Revision {
		return ErrApprovalConflict
	}
	if r.State != ApprovalPending {
		if r.Decision == decision {
			return nil
		}
		return ErrApprovalConflict
	}
	if !validApprovalDecision(decision) {
		return ErrApprovalInvalid
	}
	found := false
	for _, option := range r.Options {
		if option == decision {
			found = true
		}
	}
	if !found {
		return ErrApprovalInvalid
	}
	stamp := now.UTC()
	r.State, r.Decision, r.DecidedBy, r.DecidedAt = ApprovalDecided, decision, by, &stamp
	return nil
}

// ApprovalConfirm records the Agent's own answer. Only the Runner that owns the
// Run may confirm, and only for the decision it was given. A failed or unknown
// provider outcome never becomes a confirmation.
func ApprovalConfirm(r *ApprovalRequest, decision string, consumed bool, errorCode string, now time.Time) error {
	if r.State != ApprovalDecided || r.Decision != decision {
		return ErrApprovalConflict
	}
	if consumed {
		stamp := now.UTC()
		r.State, r.ConfirmedAt, r.ErrorCode = ApprovalConfirmed, &stamp, ""
		return nil
	}
	// The provider may or may not have acted. Record that honestly instead of
	// pretending the decision took effect.
	r.State, r.ErrorCode = ApprovalUnknown, errorCode
	return nil
}
