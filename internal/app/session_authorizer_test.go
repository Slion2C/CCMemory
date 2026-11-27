package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"agentrepo/internal/auth"
	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
	testsupport "agentrepo/internal/testsupport"
	"agentrepo/internal/transport/httpapi"
)

// authorizerFixture is one Hub directory with the repository collisions the
// authorization rules must resolve: a unique stable identity, an ambiguous
// legacy display name, and an ambiguous legacy project path.
type authorizerFixture struct {
	svc *testsupport.Service
}

func newAuthorizerFixture(t *testing.T) *authorizerFixture {
	t.Helper()
	svc, err := testsupport.OpenHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	return &authorizerFixture{svc: svc}
}

func (f *authorizerFixture) pair(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	pairing, err := f.svc.DeviceHub().CreatePairing(ctx, "desk-"+id, []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.DeviceHub().Pair(ctx, devices.PairInput{Token: pairing.Token, DeviceID: id, RuntimeID: "rt-" + id}); err != nil {
		t.Fatal(err)
	}
}

// snapshot registers one device workspace and one session in it. Every fixture
// device is paired with a full grant so the snapshot itself accepts the row; the
// authorization decision under test always comes from the caller's grants.
func (f *authorizerFixture) snapshot(t *testing.T, id, cwd, remote, nativeKey string) {
	t.Helper()
	if err := f.svc.DeviceHub().ApplyWorkspaces(context.Background(), id, devices.Presence{
		Workspaces: []sessions.RepoWorkspace{{CWD: cwd, WorktreeRoot: cwd, RemoteURL: remote, IsGit: remote != ""}},
		Sessions:   []sessions.Session{{Key: nativeKey, CWD: cwd, Updated: time.Now().UTC()}},
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *authorizerFixture) authorizer() httpapi.SessionKeyAuthorizer {
	return newSessionKeyAuthorizer(f.svc.Service, f.svc.DB)
}

// assertMatchesSnapshotDecision proves the exact-key answer equals the
// historical snapshot authorizer for one grant set and key: same presence, same
// forbidden/absent distinction, and the same returned identity.
func assertMatchesSnapshotDecision(t *testing.T, fixture *authorizerFixture, authorizer httpapi.SessionKeyAuthorizer, repos []string, key string) {
	t.Helper()
	ctx := context.Background()
	want, wantOK, wantErr := fixture.svc.Authorize(repos, key)
	got, gotOK, gotErr := authorizer.AuthorizeSessionKey(ctx, repos, key)
	if (wantErr == nil) != (gotErr == nil) || (wantErr != nil && gotErr != nil && !errors.Is(wantErr, gotErr)) {
		t.Fatalf("key %q repos %v: error mismatch: snapshot %v, exact %v", key, repos, wantErr, gotErr)
	}
	if wantOK != gotOK {
		t.Fatalf("key %q repos %v: presence mismatch: snapshot %v, exact %v", key, repos, wantOK, gotOK)
	}
	if !wantOK {
		return
	}
	if got.Key != want.Key || got.DeviceID != want.DeviceID || got.SyncKey != want.SyncKey || got.RepoKey != want.RepoKey {
		t.Fatalf("key %q repos %v: identity mismatch: snapshot %+v, exact %+v", key, repos, want, got)
	}
}

func TestHubSessionKeyAuthorizerMatchesSnapshotAuthorization(t *testing.T) {
	f := newAuthorizerFixture(t)
	// alpha: one unique repository, then a second device with the same display
	// name "alpha" but a different stable identity. beta is unique.
	f.pair(t, "dev-alpha")
	f.pair(t, "dev-alpha-copy")
	f.pair(t, "dev-beta")
	f.snapshot(t, "dev-alpha", "/work/alpha", "https://host/org/a/alpha.git", "claude:alpha")
	f.snapshot(t, "dev-alpha-copy", "/work/alpha-copy", "https://host/org/c/alpha.git", "claude:alpha-copy")
	f.snapshot(t, "dev-beta", "/work/beta", "https://host/org/b/beta.git", "claude:beta")
	// The same project path on two devices with different repositories makes a
	// legacy path grant ambiguous even though each repository is unique.
	f.pair(t, "dev-shared-a")
	f.pair(t, "dev-shared-b")
	f.snapshot(t, "dev-shared-a", "/work/shared", "https://host/org/s/shared-a.git", "claude:shared-a")
	f.snapshot(t, "dev-shared-b", "/work/shared", "https://host/org/s/shared-b.git", "claude:shared-b")

	authorizer := f.authorizer()
	keys := []string{
		"device:dev-alpha:claude:alpha",
		"device:dev-alpha-copy:claude:alpha-copy",
		"device:dev-beta:claude:beta",
		"device:dev-shared-a:claude:shared-a",
		"device:dev-shared-b:claude:shared-b",
		"device:dev-alpha:claude:missing",
	}
	grants := [][]string{
		nil,
		{"*"},
		{"git:host/org/a/alpha"},
		{"git:host/org/b/beta"},
		{"git:host/org/missing"},
		{"alpha"},
		{"beta"},
		{"/work/beta"},
		{"/work/alpha"},
		{"/work/shared"},
	}
	for _, repos := range grants {
		for _, key := range keys {
			assertMatchesSnapshotDecision(t, f, authorizer, repos, key)
		}
	}
}

// A revoked device disappears from the active directory snapshot, so the exact
// lookup must stop resolving its sessions too.
func TestHubSessionKeyAuthorizerHidesRevokedDeviceSessions(t *testing.T) {
	f := newAuthorizerFixture(t)
	f.pair(t, "dev-revoked")
	f.snapshot(t, "dev-revoked", "/work/revoked", "https://host/org/r/revoked.git", "claude:revoked")
	authorizer := f.authorizer()
	key := "device:dev-revoked:claude:revoked"
	assertMatchesSnapshotDecision(t, f, authorizer, []string{"git:host/org/r/revoked"}, key)
	assertMatchesSnapshotDecision(t, f, authorizer, []string{"*"}, key)

	if err := f.svc.DeviceHub().Revoke(context.Background(), "dev-revoked"); err != nil {
		t.Fatal(err)
	}
	assertMatchesSnapshotDecision(t, f, authorizer, []string{"git:host/org/r/revoked"}, key)
	if _, ok, err := authorizer.AuthorizeSessionKey(context.Background(), []string{"*"}, key); ok || err != nil {
		t.Fatalf("revoked session = ok %v err %v", ok, err)
	}
}

// A session stored for this Hub's own local device keeps its un-namespaced key
// in the snapshot; the exact lookup must accept that key shape as well.
func TestHubSessionKeyAuthorizerResolvesLocalDeviceKey(t *testing.T) {
	f := newAuthorizerFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := f.svc.DB.ReplaceDirectory(ctx, f.svc.DB.DeviceID(), []sessions.Session{{
		Key: "claude:local", Agent: "claude", CWD: "/work/local", Project: "/work/local",
		RepoKey: "git:host/org/local", RepoName: "local", Updated: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	authorizer := f.authorizer()
	for _, repos := range [][]string{{"*"}, {"git:host/org/local"}, {"local"}} {
		assertMatchesSnapshotDecision(t, f, authorizer, repos, "claude:local")
	}
}

// The composition root installs the exact-key authorizer only for Hub mode.
func TestHubSessionKeyAuthorizerInjection(t *testing.T) {
	res, err := openResources(t.TempDir(), nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Close() })

	hub := hubSessionKeyAuthorizer(Config{Kind: Hub}, res)
	if hub == nil {
		t.Fatal("Hub mode did not inject a SessionKeyAuthorizer")
	}
	if item, ok, err := hub.AuthorizeSessionKey(context.Background(), []string{"*"}, "device:missing:claude:missing"); ok || err != nil || item.Key != "" {
		t.Fatalf("missing full-grant session = %+v %v %v", item, ok, err)
	}
	if got := hubSessionKeyAuthorizer(Config{Kind: Local}, res); got != nil {
		t.Fatal("Local mode must keep the nil snapshot fallback")
	}
	if got := hubSessionKeyAuthorizer(Config{Kind: Hub}, nil); got != nil {
		t.Fatal("nil resources must keep the nil snapshot fallback")
	}
}

// Exported errors keep the transport behavior unchanged: a restricted caller
// cannot distinguish a foreign session from a missing one.
func TestHubSessionKeyAuthorizerForbiddenIsIndistinguishable(t *testing.T) {
	f := newAuthorizerFixture(t)
	f.pair(t, "dev-forbidden")
	f.snapshot(t, "dev-forbidden", "/work/forbidden", "https://host/org/f/forbidden.git", "claude:forbidden")
	authorizer := f.authorizer()
	ctx := context.Background()
	foreign, foreignOK, foreignErr := authorizer.AuthorizeSessionKey(ctx, []string{"git:host/org/other"}, "device:dev-forbidden:claude:forbidden")
	missing, missingOK, missingErr := authorizer.AuthorizeSessionKey(ctx, []string{"git:host/org/other"}, "device:dev-forbidden:claude:missing")
	if foreignOK || missingOK || foreign.Key != "" || missing.Key != "" {
		t.Fatalf("restricted denial leaked a row: foreign %+v missing %+v", foreign, missing)
	}
	if !errors.Is(foreignErr, auth.ErrForbidden) || !errors.Is(missingErr, auth.ErrForbidden) {
		t.Fatalf("denial must be forbidden: foreign %v missing %v", foreignErr, missingErr)
	}
}
