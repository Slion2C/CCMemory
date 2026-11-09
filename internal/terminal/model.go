package terminal

import (
	"time"
)

// Launch is the public shape returned by POST /api/sessions/{key}/open and
// GET /api/status. It never contains the worker token or any path to a spec.
type Launch struct {
	ID      string    `json:"id"`
	Key     string    `json:"key"`
	Agent   string    `json:"agent"`
	CWD     string    `json:"cwd"`
	Status  string    `json:"status"`
	Error   string    `json:"error,omitempty"`
	Created time.Time `json:"created"`
	// NativeSessionID is the Agent's own session id once a transcript has been
	// bound to this launch. A new session starts empty and is filled by the
	// directory match, so the GUI can attach without a hook.
	NativeSessionID string `json:"nativeSessionId,omitempty"`
	// Activity is the derived turn activity of the bound transcript. It is
	// advisory: the terminal remains the only writer of the session.
	Activity string `json:"activity,omitempty"`
	// TranscriptPath is server-internal. It is never sent to a scoped caller.
	TranscriptPath    string    `json:"-"`
	ActivityUpdatedAt time.Time `json:"activityUpdatedAt,omitempty"`
}

// Spec is the launch registry record written by the service at
// <data-dir>/launches/<id>.json and read by the worker.
type Spec struct {
	ID         string   `json:"id"`
	Key        string   `json:"key"`
	Agent      string   `json:"agent"`
	SessionID  string   `json:"sessionId"`
	CWD        string   `json:"cwd"`
	Home       string   `json:"home"`
	Executable string   `json:"executable"`
	Args       []string `json:"args"`
	// Writable is the protocol-level browser-input switch. It is false unless a
	// browser explicitly enables it; both the service proxy and the worker drop
	// browser input while it stays false.
	Writable bool      `json:"writable"`
	Created  time.Time `json:"created"`
}

// State is the status record written by the worker at
// <data-dir>/launches/<id>.state. The service overlays it on the spec.
type State struct {
	ID      string    `json:"id"`
	Key     string    `json:"key"`
	Agent   string    `json:"agent"`
	CWD     string    `json:"cwd"`
	Status  string    `json:"status"`
	Error   string    `json:"error,omitempty"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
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
