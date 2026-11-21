package httpapi

import (
	"context"
	"io"
	"os"
	"time"

	"agentrepo/internal/auth"
	"agentrepo/internal/content"
	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
)

// AuthService is the capability surface consumed by HTTP handlers.
type AuthService interface {
	LoginPassword(ctx context.Context, password string) (string, auth.AuthPrincipal, error)
	LoginToken(ctx context.Context, token string) (string, auth.AuthPrincipal, error)
	Authenticate(ctx context.Context, token string) (auth.AuthPrincipal, error)
	Logout(ctx context.Context, token string) error
	IssueToken(ctx context.Context, label string, repos []string) (string, time.Time, []string, error)
	IssueAccessToken(ctx context.Context, label string, repos []string) (auth.IssuedAccessToken, error)
	ListAccessTokens(ctx context.Context, cursor string, limit int) (auth.TokenPage, error)
	RevokeAccessToken(ctx context.Context, id string) error
}

// DeviceService is the capability surface consumed by HTTP handlers.
type DeviceService interface {
	WithGeneration(string, uint64, func() error) error
	AttachWithGeneration(context.Context, string, func()) (uint64, func(), error)
	SubscribeRefresh() (chan struct{}, func())
	ApplyWorkspacesForGeneration(context.Context, string, uint64, devices.Presence) error
	CreatePairing(ctx context.Context, name string, repos []string) (devices.PairingToken, error)
	Pair(ctx context.Context, req devices.PairInput) (string, error)
	Authenticate(ctx context.Context, token string) (devices.Device, error)
	List(ctx context.Context) ([]devices.Device, error)
	Revoke(ctx context.Context, id string) error
	Touch(ctx context.Context, id string, frame devices.Presence) (bool, error)
	Attach(ctx context.Context, token string, closeFn func()) (func(), error)
	CloseAll()
	ApplyHistoryBatchForGeneration(context.Context, string, uint64, devices.Presence) (sessions.SyncBoundary, int64, error)
	SyncCursors(context.Context, string) (map[string]sessions.HistoryCursor, error)
}

type EventService interface {
	SubscribeEvents() (<-chan sessions.HubEvent, func())
	LatestEventSeq(context.Context) (int64, error)
	EventsAfter(context.Context, []string, int64) ([]sessions.HubEvent, error)
	AuthorizeEvent([]string, sessions.HubEvent) (bool, error)
	PublishEvent(sessions.HubEvent)
	EventRepoKey(string, string) string
}

// ContentService is the capability surface consumed by HTTP handlers.
type ContentService interface {
	Init(ctx context.Context, spec content.BlobSpec, caller content.BlobCaller) (content.UploadState, error)
	Status(ctx context.Context, uploadID string, caller content.BlobCaller) (content.UploadState, error)
	PutPart(ctx context.Context, uploadID string, caller content.BlobCaller, partNo int, declaredSHA string, body io.Reader) (content.BlobPart, error)
	Complete(ctx context.Context, uploadID string, caller content.BlobCaller) (content.CompleteResult, error)
	Abort(ctx context.Context, uploadID string, caller content.BlobCaller) error
	AuthorizedRef(ctx context.Context, sha256 string, caller content.BlobCaller) (content.BlobRef, error)
	OpenObject(ctx context.Context, sha256 string) (*os.File, content.BlobObject, error)
	VerifyObject(ctx context.Context, sha256 string) (content.VerifyObject, error)
	VerifyAll(ctx context.Context) (content.VerifyReport, error)
}

// TerminalService is the capability surface consumed by HTTP handlers.
type TerminalService interface {
	Launch(key, agent, id, cwd, home string) (terminal.Launch, error)
	States() []terminal.Launch
	Acknowledge(id string) error
	Supports(agent string) bool
	Endpoint(id string) (terminal.WorkerEndpoint, error)
}

// SessionBinder persists the native session a new launch turned out to be.
// BindSessionFromHook is for a binding the Agent itself reported, which is
// authoritative and skips the pre-launch exclusion snapshot.
type SessionBinder interface {
	BindSession(id string, item sessions.Session) error
	BindSessionFromHook(id string, item sessions.Session) error
}

// ActivityReader derives turn activity from a native transcript without opening
// a live stream. Local mode wires it; a process without it reports no activity.
type ActivityReader interface {
	TurnState(session sessions.Session) (sessions.TurnState, error)
}

// SessionDirectory is the catalog capability consumed by HTTP handlers.
type SessionDirectory interface {
	List() ([]sessions.Session, string, error)
	Refresh() ([]string, []sessions.WarningDetail, error)
	Get(key string) (sessions.Session, bool, error)
	History(key string, before int64) (sessions.History, bool, error)
	Roots() []sessions.Root
	Annotation(key string) (sessions.Annotation, error)
	SetAnnotation(key string, a sessions.Annotation) error
	Apply(s sessions.Session) (sessions.Session, error)
}

// RepositoryDirectory supplies persisted workspace metadata and snapshot epochs.
type RepositoryDirectory interface {
	RepositoriesFor([]sessions.Session) ([]sessions.RepositorySummary, error)
	DeviceSnapshotStates() (map[string]bool, error)
	IsLocalSession(sessions.Session) bool
}

// SessionAuthorizer checks the session and repository grants against one snapshot.
type SessionAuthorizer interface {
	Authorize([]string, string) (sessions.Session, bool, error)
}

// SessionKeyAuthorizer is the exact-key optimization of SessionAuthorizer used
// on hot paths (terminal keystrokes, viewer heartbeats, execution visibility).
// It must answer for one session key without materializing the whole directory
// snapshot, and it must apply the same repository boundary as the snapshot
// path: admin/full-grant bypass, exact repo-key match, and legacy display-name
// or project-path alias resolution. The composition root injects it; a Server
// without one keeps the historical full-snapshot behaviour.
type SessionKeyAuthorizer interface {
	AuthorizeSessionKey(ctx context.Context, repos []string, key string) (sessions.Session, bool, error)
}
