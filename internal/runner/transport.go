package runner

import (
	"context"

	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
)

type Transport interface {
	Pair(context.Context, devices.PairInput) (string, error)
	Connect(context.Context, string) (Control, error)
}
type Control interface {
	Send(context.Context, devices.Presence) error
	Receive(context.Context) (devices.Presence, error)
	Close() error
}

// WorkspaceSource observes native sessions and Git metadata without writing them.
type WorkspaceSource interface {
	Snapshot(context.Context, string) ([]sessions.Session, []sessions.RepoWorkspace, error)
}

// WorkspaceScanner discovers files only when the Hub requests a new directory.
// Periodic protocol work uses WorkspaceSource's already discovered sessions.
type WorkspaceScanner interface {
	Scan(context.Context, string) error
}
