package terminal

import (
	command "agentrepo/internal/agents/command"
	"time"
)

// Launch is the public shape returned by POST /api/sessions/{key}/open and
// GET /api/status. It never contains the worker token or any path to a spec.
type Launch struct {
	ID                string    `json:"id"`
	Key               string    `json:"key"`
	Agent             string    `json:"agent"`
	CWD               string    `json:"cwd"`
	Status            string    `json:"status"`
	Error             string    `json:"error,omitempty"`
	Created           time.Time `json:"created"`
	NativeSessionID   string    `json:"nativeSessionId,omitempty"`
	Activity          string    `json:"activity,omitempty"`
	TranscriptPath    string    `json:"-"`
	ActivityUpdatedAt time.Time `json:"activityUpdatedAt,omitempty"`
	Home              string    `json:"-"`
	DiscoveryReady    bool      `json:"-"`
	KnownSessionIDs   []string  `json:"-"`
}

// Spec is the launch registry record written by the service at
// <data-dir>/launches/<id>.json and read by the worker.
// PathNoteFileName is the launch-scoped sidecar a Runner may write into a
// managed Agent home when a restored session moved to a different absolute
// path. The worker reads it and hands it to hook-capable Agents as
// SessionStart context, so the model learns the source→target mapping without
// rewriting any native history bytes.
const PathNoteFileName = ".agentrepo-path-note"

type Spec struct {
	ID  string `json:"id"`
	Key string `json:"key"`
	// LockKey identifies the physical native copy. Key remains the catalog key.
	// Empty in older records, whose workers still lock Key.
	LockKey    string `json:"lockKey,omitempty"`
	Agent      string `json:"agent"`
	SessionID  string `json:"sessionId"`
	CWD        string `json:"cwd"`
	Home       string `json:"home"`
	Executable string `json:"executable"`
	// CLI is the Agent's executable descriptor, captured when the launch is
	// built so the worker needs no Agent list of its own.
	CLI  command.CLI `json:"cli"`
	Args []string    `json:"args"`
	// Env is the launch-scoped environment for the Agent process only. It is
	// applied over the worker's own environment, so an Agent can be given a
	// proxy without depending on whoever started the Runner. It never contains
	// credentials: proxy URLs with userinfo are rejected before a spec is written.
	Env []string `json:"env,omitempty"`
	// SharedLockDir and OwnerMode let a worker fence its native copy across
	// AgentRepo instances on one machine (Local mode versus a Hub Runner).
	SharedLockDir   string   `json:"sharedLockDir,omitempty"`
	OwnerMode       string   `json:"ownerMode,omitempty"`
	DiscoveryReady  bool     `json:"discoveryReady,omitempty"`
	KnownSessionIDs []string `json:"knownSessionIds,omitempty"`
	// Writable is the protocol-level browser-input switch. It is false unless a
	// browser explicitly enables it; both the service proxy and the worker drop
	// browser input while it stays false.
	Writable bool      `json:"writable"`
	Created  time.Time `json:"created"`
}

// SessionLockKey returns the persisted worker lock identity, including the
// legacy fallback needed when inspecting workers started by older versions.
func (s Spec) SessionLockKey() string {
	if s.LockKey != "" {
		return s.LockKey
	}
	return s.Key
}

// State is the status record written by the worker at
// <data-dir>/launches/<id>.state. The service overlays it on the spec.
type State struct {
	ID                string    `json:"id"`
	Key               string    `json:"key"`
	Agent             string    `json:"agent"`
	CWD               string    `json:"cwd"`
	Status            string    `json:"status"`
	Error             string    `json:"error,omitempty"`
	Created           time.Time `json:"created"`
	NativeSessionID   string    `json:"nativeSessionId,omitempty"`
	Activity          string    `json:"activity,omitempty"`
	TranscriptPath    string    `json:"transcriptPath,omitempty"`
	ActivityUpdatedAt time.Time `json:"activityUpdatedAt,omitempty"`
	Home              string    `json:"-"`
	DiscoveryReady    bool      `json:"-"`
	KnownSessionIDs   []string  `json:"-"`
	Updated           time.Time `json:"updated"`
}

// LaunchError marks a launch failure with a message that is safe and useful to
// show the user; the server renders these as HTTP 409. A blocking launch also
// fills LaunchID/Status so the UI can offer the live terminal instead of a bare
// error. NotFound marks a record that does not exist (HTTP 404).
type LaunchError struct {
	Message  string
	Reason   string
	LaunchID string
	Status   string
	NotFound bool
}

func (e *LaunchError) Error() string { return e.Message }
