package lineage

import (
	"errors"
	"time"
)

// Transport policies decide what one lineage may upload. The policy is a session
// fact, frozen into each Run when it is reserved, and it is enforced twice: the
// Runner refuses to send, and the Hub refuses to apply. A phone-only remote
// control session must not leave a copy of the conversation, the native files or
// the code package on the Hub.
const (
	// TransportPolicySync is the historical behaviour: canonical history,
	// projections, deltas and checkpoints flow to the Hub under the byte budget.
	TransportPolicySync = "sync"
	// TransportPolicyConnectOnly limits the session to live remote control. The
	// Runner never uploads history, projections, deltas, dependency objects or
	// checkpoints, and the Hub refuses those writes even if one arrives.
	TransportPolicyConnectOnly = "connect-only"
	// TransportPolicyVersion is the contract version stamped on the session and
	// frozen into each Run. An unsupported version is refused, never downgraded.
	TransportPolicyVersion = 1
)

// ErrTransportPolicy means a policy change is not allowed in the current state,
// or an upload was refused because the lineage is connect-only. It is a terminal
// answer: retrying the same request cannot succeed without changing the session.
var ErrTransportPolicy = errors.New("transport_policy_refused")

// ErrRemoteControl means a remote-only controller is currently attached to this
// session, so content uploads are paused for as long as it stays attached. It is
// transient: the same request succeeds once the controller detaches. Callers must
// keep their pending work instead of discarding it.
var ErrRemoteControl = errors.New("remote_control_active")

// remoteControlPaused reports whether an attached remote-only controller is
// suppressing content uploads for this lineage. A nil hook means the deployment
// does not track controllers, so nothing is suppressed.
func (s *Service) remoteControlPaused(lineageID string) bool {
	return s.remoteControl != nil && s.remoteControl(lineageID)
}

// NormalizeTransportPolicy maps the empty value, which every pre-policy record
// carries, to the historical sync policy.
func NormalizeTransportPolicy(policy string) string {
	if policy == "" {
		return TransportPolicySync
	}
	return policy
}

// ValidTransportPolicy reports whether policy is a known contract value.
func ValidTransportPolicy(policy string) bool {
	switch policy {
	case TransportPolicySync, TransportPolicyConnectOnly:
		return true
	}
	return false
}

// ConnectOnly reports whether this lineage may upload session content. A read
// that predates the policy field normalizes to sync, so old records keep working.
func (s State) ConnectOnly() bool {
	return NormalizeTransportPolicy(s.TransportPolicy) == TransportPolicyConnectOnly
}

// connectOnlyContentAction reports whether an action carries session content to
// the Hub. Actions that only describe control state, process facts or metadata
// are deliberately absent: connect-only sessions still need copies, leases,
// start/stop evidence and diagnostics.
func connectOnlyContentAction(action string) bool {
	switch action {
	case "history.batch", "live.publish", "checkpoint.put", "checkpoint.progress",
		"fork.create", "branch.capture":
		return true
	}
	return false
}

// setTransportPolicy applies an explicit operator decision. It requires a
// quiescent lineage: an active reservation, a live lease or a pending checkpoint
// request would make the meaning of a mid-flight switch ambiguous. The caller is
// authenticated by the transport, so the decision cannot be spoofed by a body.
func setTransportPolicy(state *State, caller Caller, q Request, now time.Time) (Result, error) {
	next := NormalizeTransportPolicy(q.TransportPolicy)
	if !ValidTransportPolicy(next) {
		return Result{}, ErrConflict
	}
	if caller.Principal == "" || !caller.Admin {
		return Result{}, ErrForbidden
	}
	if state.Reservation != nil || state.CheckpointRequest != nil || state.Lease != nil {
		return Result{}, ErrTransportPolicy
	}
	if r, ok := state.Runs[state.CurrentRun]; ok && r.State != "stopped" && r.State != "not_started" {
		return Result{}, ErrTransportPolicy
	}
	current := NormalizeTransportPolicy(state.TransportPolicy)
	if current == next && state.TransportPolicyVersion == TransportPolicyVersion {
		return Result{}, nil
	}
	state.TransportPolicy = next
	state.TransportPolicyVersion = TransportPolicyVersion
	stamp := now.UTC()
	state.TransportPolicyUpdatedAt = &stamp
	state.UpdatedAt = now
	return Result{}, nil
}

// runTransportPolicy returns the policy frozen on a Run, falling back to the
// session policy for Runs reserved before the field existed.
func runTransportPolicy(state *State) string {
	if state == nil {
		return TransportPolicySync
	}
	if r, ok := state.Runs[state.CurrentRun]; ok && r.TransportPolicy != "" {
		return NormalizeTransportPolicy(r.TransportPolicy)
	}
	return NormalizeTransportPolicy(state.TransportPolicy)
}
