package httpapi

import (
	"context"
	"errors"
	"testing"

	"agentrepo/internal/auth"
	"agentrepo/internal/sessions"
)

// countingSessionDirectory records directory scans so a test can prove a hot
// path did not materialize the whole snapshot.
type countingSessionDirectory struct {
	items     []sessions.Session
	listCalls int
	listErr   error
}

func (d *countingSessionDirectory) List() ([]sessions.Session, string, error) {
	d.listCalls++
	if d.listErr != nil {
		return nil, "", d.listErr
	}
	return d.items, "", nil
}

func (d *countingSessionDirectory) Refresh() ([]string, []sessions.WarningDetail, error) {
	if d.listErr != nil {
		return nil, nil, d.listErr
	}
	return nil, nil, nil
}

func (d *countingSessionDirectory) Get(key string) (sessions.Session, bool, error) {
	for _, item := range d.items {
		if item.Key == key {
			return item, true, nil
		}
	}
	return sessions.Session{}, false, nil
}

func (d *countingSessionDirectory) History(string, int64) (sessions.History, bool, error) {
	return sessions.History{}, false, nil
}

func (d *countingSessionDirectory) Roots() []sessions.Root { return nil }

func (d *countingSessionDirectory) Annotation(string) (sessions.Annotation, error) {
	return sessions.Annotation{}, nil
}

func (d *countingSessionDirectory) SetAnnotation(string, sessions.Annotation) error { return nil }

func (d *countingSessionDirectory) Apply(item sessions.Session) (sessions.Session, error) {
	return item, nil
}

// recordingSessionKeyAuthorizer is the exact-key seam: it answers one session
// key at a time and records the keys the hot path asked about.
type recordingSessionKeyAuthorizer struct {
	calls []string
	items map[string]sessions.Session
}

func (a *recordingSessionKeyAuthorizer) AuthorizeSessionKey(_ context.Context, _ []string, key string) (sessions.Session, bool, error) {
	a.calls = append(a.calls, key)
	item, ok := a.items[key]
	return item, ok, nil
}

func remoteExecutionView() sessions.ExecutionView {
	return sessions.ExecutionView{
		Key:        "lineage-1",
		CurrentRun: "run-1",
		Runs: map[string]sessions.RunView{
			"run-1": {ID: "run-1", DeviceID: "dev-1", NativeKey: "claude:session", State: sessions.RunRunning},
		},
	}
}

// The per-keystroke authorization check used to call directory().List() on every
// browser frame for a restricted token. An injected exact-key authorizer must
// answer from one session key without scanning the directory.
func TestRemoteAllowedUsesExactKeyAuthorizerWithoutDirectoryList(t *testing.T) {
	key := "device:dev-1:claude:session"
	dir := &countingSessionDirectory{listErr: errors.New("directory List must not run")}
	authorizer := &recordingSessionKeyAuthorizer{
		items: map[string]sessions.Session{
			key: {Key: key, SyncKey: "claude:session", DeviceID: "dev-1", RepoKey: "git:host/repo"},
		},
	}
	srv := &Server{Sessions: dir, SessionKeys: authorizer}
	principal := auth.AuthPrincipal{Authenticated: true, AllowedRepos: []string{"git:host/repo"}}

	if !srv.remoteAllowedContext(context.Background(), remoteExecutionView(), principal) {
		t.Fatal("an exactly authorized session was denied")
	}
	if dir.listCalls != 0 {
		t.Fatalf("directory List calls = %d, want 0", dir.listCalls)
	}
	if len(authorizer.calls) != 1 || authorizer.calls[0] != key {
		t.Fatalf("authorizer calls = %v, want [%s]", authorizer.calls, key)
	}
}

func TestRemoteAllowedExactKeyAuthorizerDeniesUnknownKey(t *testing.T) {
	dir := &countingSessionDirectory{listErr: errors.New("directory List must not run")}
	srv := &Server{Sessions: dir, SessionKeys: &recordingSessionKeyAuthorizer{}}
	principal := auth.AuthPrincipal{Authenticated: true, AllowedRepos: []string{"git:host/repo"}}
	if srv.remoteAllowedContext(context.Background(), remoteExecutionView(), principal) {
		t.Fatal("an unknown session key was authorized")
	}
	if dir.listCalls != 0 {
		t.Fatalf("directory List calls = %d, want 0", dir.listCalls)
	}
}

// Without an injected authorizer the historical snapshot decision is retained
// verbatim, so restricted-token semantics (legacy repo aliases included) do not
// change until the composition root wires the exact-key authorizer.
func TestRemoteAllowedKeepsSnapshotDecisionWithoutAuthorizer(t *testing.T) {
	key := "device:dev-1:claude:session"
	dir := &countingSessionDirectory{items: []sessions.Session{
		{Key: key, SyncKey: "claude:session", DeviceID: "dev-1", RepoKey: "git:host/repo"},
	}}
	srv := &Server{Sessions: dir}
	principal := auth.AuthPrincipal{Authenticated: true, AllowedRepos: []string{"git:host/repo"}}
	if !srv.remoteAllowedContext(context.Background(), remoteExecutionView(), principal) {
		t.Fatal("the snapshot fallback denied an authorized session")
	}
	if dir.listCalls != 1 {
		t.Fatalf("directory List calls = %d, want 1", dir.listCalls)
	}
}
