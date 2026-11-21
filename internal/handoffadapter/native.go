package handoffadapter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
)

// NativeErrorKind classifies an Agent-specific failure before the shared
// pipeline maps it onto the handoff contract. Native implementations report
// what happened; they never decide whether the handoff is retryable.
type NativeErrorKind string

const (
	NativeTimeout     NativeErrorKind = "timeout"
	NativeOutputLimit NativeErrorKind = "output_limit"
	NativeUnavailable NativeErrorKind = "unavailable"
	NativeUnsupported NativeErrorKind = "unsupported"
	NativeInvalid     NativeErrorKind = "invalid"
	NativeUnknown     NativeErrorKind = "unknown"
)

// NativeError carries the classification of one native failure. Proof is only
// meaningful for target creation: it records what the Agent could prove about
// a thread it may or may not have started.
type NativeError struct {
	Kind  NativeErrorKind
	Proof handoff.TargetCreateProof
	Err   error
}

func (e *NativeError) Error() string {
	if e.Err == nil {
		return string(e.Kind)
	}
	return fmt.Sprintf("%s：%v", e.Kind, e.Err)
}

func (e *NativeError) Unwrap() error { return e.Err }

// nativeError builds a classified native failure.
func nativeError(kind NativeErrorKind, err error) error {
	return &NativeError{Kind: kind, Err: err}
}

// nativeErrorf builds a classified native failure with context.
func nativeErrorf(kind NativeErrorKind, format string, args ...any) error {
	return &NativeError{Kind: kind, Err: fmt.Errorf(format, args...)}
}

// nativeKind extracts the classification from err, if any.
func nativeKind(err error) (NativeErrorKind, bool) {
	var native *NativeError
	if errors.As(err, &native) {
		return native.Kind, true
	}
	return "", false
}

// NativeProbe is the raw capability result a native adapter can measure. The
// shared pipeline turns it into operator-facing preflight text.
type NativeProbe struct {
	AgentVersion  string
	AuthReady     bool
	AuthDetail    string
	CapabilityErr error
}

// SummaryTurn is one read-only turn against a restored source cut.
type SummaryTurn struct {
	Home      string
	CWD       string
	SessionID string
	Skill     []byte
	Timeout   time.Duration
	MaxOutput int64
}

// CreateRequest asks one target Agent to create a native session whose first
// visible user message is Message. Home is the canonical target home the
// pipeline resolved before any download.
type CreateRequest struct {
	Home    string
	CWD     string
	Message string
}

// CreatedSession is the neutral result of a native creation. A non-empty
// ThreadID means the native session exists even when Err is non-nil; the
// pipeline records it before reporting so a retry can never create a second
// one.
type CreatedSession struct {
	ThreadID           string
	NativePath         string
	CWD                string
	TurnStatus         string
	FirstTurnCompleted bool
	Recovered          bool
}

// ReadRequest asks a native adapter to read one existing target session and
// prove its identity. The shared pipeline checks the injection message against
// the returned history.
type ReadRequest struct {
	ThreadID        string
	NativePath      string
	CWD             string
	InjectedMessage string
	Home            string
}

// SourceNative is the Agent-specific half of the source summary pipeline.
type SourceNative interface {
	Agent() string
	Home() (string, error)
	Probe(ctx context.Context, record handoff.Record) (NativeProbe, error)
	// SeedHome copies credentials or configuration the native turn needs into
	// the isolated home. It must never mutate the source home.
	SeedHome(ctx context.Context, isolatedHome string) error
	// RunSummaryTurn resumes the restored session and returns the six-section
	// body. It must not execute the summarized tasks or modify files.
	RunSummaryTurn(ctx context.Context, turn SummaryTurn) (string, error)
	// UserMessages returns genuine user messages from the restored transcript.
	UserMessages(home, sessionID string) ([]string, error)
}

// SourceNativeWithoutCut is implemented by a source adapter whose native
// state cannot be restored into an isolated home (it shares one device-wide
// store). The pipeline then skips the isolated home and the cut restore; the
// adapter's Home() must be the device-wide native home and RunSummaryTurn
// must read it there.
type SourceNativeWithoutCut interface{ SharedNativeStore() bool }

// TargetNativePathlessRetry is implemented by a target adapter whose native
// store has no file per session and whose creation is idempotent by a
// pre-assigned session ID. A local receipt with an empty native path is then
// still retriable by ID instead of being refused as corrupt.
type TargetNativePathlessRetry interface{ PathlessRetry() bool }

// TargetNative is the Agent-specific half of the target creation pipeline.
type TargetNative interface {
	Agent() string
	Home() (string, error)
	Probe(ctx context.Context, record handoff.Record) (NativeProbe, error)
	// CreateSession creates the native session. It returns a non-empty
	// CreatedSession.ThreadID whenever the Agent printed or wrote an identity,
	// even if the turn later timed out or failed.
	CreateSession(ctx context.Context, req CreateRequest) (CreatedSession, error)
	// ReadSession reads an existing native session and returns its identity,
	// redacted history and head. It does not validate the injection message;
	// the shared pipeline does that from the same lines the Hub will import.
	ReadSession(ctx context.Context, req ReadRequest) (handoffengine.TargetCreation, error)
}
