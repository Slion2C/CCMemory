package hub

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/hubdb"
)

func TestPasswordAndTokenLogin(t *testing.T) {
	auth := NewAuthenticator(openAuthStore(t), "correct-horse")
	ctx := context.Background()
	if _, _, err := auth.LoginPassword(ctx, "wrong"); !errors.Is(err, ErrLoginFailed) {
		t.Fatalf("wrong password = %v", err)
	}
	if _, _, err := auth.LoginPassword(ctx, ""); !errors.Is(err, ErrLoginFailed) {
		t.Fatalf("empty password = %v", err)
	}
	raw, principal, err := auth.LoginPassword(ctx, "correct-horse")
	if err != nil || !principal.Admin || !principal.Authenticated || !FullAccess(principal.AllowedRepos) {
		t.Fatalf("login = %q %+v %v", raw, principal, err)
	}
	again, err := auth.Authenticate(ctx, raw)
	if err != nil || again.ID != principal.ID || !again.Admin {
		t.Fatalf("authenticate = %+v %v", again, err)
	}
	if err := auth.Logout(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if got, err := auth.Authenticate(ctx, raw); err != nil || got.Authenticated {
		t.Fatalf("revoked session still authenticates: %+v %v", got, err)
	}

	issued, expires, repos, err := auth.IssueToken(ctx, "笔记本", []string{" alpha ", "alpha", "beta"})
	if err != nil || !expires.After(time.Now()) || len(repos) != 2 {
		t.Fatalf("issue = %q %v %v %v", issued, expires, repos, err)
	}
	cookie, scoped, err := auth.LoginToken(ctx, issued)
	if err != nil || scoped.Admin || !CanAccessRepo(scoped.AllowedRepos, "alpha") || CanAccessRepo(scoped.AllowedRepos, "gamma") {
		t.Fatalf("token login = %q %+v %v", cookie, scoped, err)
	}
	if _, err := auth.Authenticate(ctx, issued); err != nil {
		t.Fatal(err)
	}
	if err := auth.Logout(ctx, cookie); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, issued); err != nil {
		t.Fatal("logging out the browser session revoked the access token")
	}
}

func TestCanAccessRepoAndDecideHideMissing(t *testing.T) {
	full := []string{"*"}
	scoped := []string{"alpha"}
	if !CanAccessRepo(full, "anything") || !CanAccessRepo(scoped, "alpha") || CanAccessRepo(scoped, "beta") {
		t.Fatal("CanAccessRepo mismatch")
	}
	items := []model.Session{{Key: "a", Project: "alpha"}, {Key: "b", Project: "beta"}}
	filtered := FilterSessions(items, scoped)
	if len(filtered) != 1 || filtered[0].Key != "a" {
		t.Fatalf("filtered = %+v", filtered)
	}
	if got := FilterSessions(items, full); len(got) != 2 {
		t.Fatalf("full grant = %+v", got)
	}

	_, ok, err := Decide(scoped, model.Session{}, false, nil)
	if ok || !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing scoped = ok %v err %v", ok, err)
	}
	_, ok, err = Decide(scoped, model.Session{Project: "beta"}, true, nil)
	if ok || !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign scoped = ok %v err %v", ok, err)
	}
	item, ok, err := Decide(scoped, model.Session{Project: "alpha", Key: "a"}, true, nil, items)
	if err != nil || !ok || item.Key != "a" {
		t.Fatalf("allowed = %+v %v %v", item, ok, err)
	}
	_, ok, err = Decide(full, model.Session{}, false, nil)
	if ok || err != nil {
		t.Fatalf("missing admin = ok %v err %v", ok, err)
	}

	svc := openService(t)
	if _, _, err := svc.Authorize(scoped, "missing"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("service authorize = %v", err)
	}
	listed, _, err := svc.SessionsFor(scoped)
	if err != nil || len(listed) != 0 {
		t.Fatalf("empty scoped list = %+v %v", listed, err)
	}
}

func TestLegacyRepositoryAliasesRejectAmbiguousIdentities(t *testing.T) {
	items := []model.Session{
		{Key: "one", DeviceID: "device-a", RepoKey: "git:host/org/one", RepoName: "demo", Project: "/same/demo"},
		{Key: "two", DeviceID: "device-b", RepoKey: "git:host/org/two", RepoName: "demo", Project: "/same/demo"},
	}
	if got := FilterSessions(items, []string{"demo"}); len(got) != 0 {
		t.Fatalf("ambiguous short name was authorized: %+v", got)
	}
	if got := FilterSessions(items, []string{"/same/demo"}); len(got) != 0 {
		t.Fatalf("ambiguous project path was authorized: %+v", got)
	}
	if got := FilterSessions(items, []string{"git:host/org/one"}); len(got) != 1 || got[0].Key != "one" {
		t.Fatalf("stable key did not authorize exactly one identity: %+v", got)
	}
	for _, item := range items {
		if _, ok, err := Decide([]string{"demo"}, item, true, nil, items); ok || !errors.Is(err, ErrForbidden) {
			t.Fatalf("ambiguous session was authorized: item=%+v ok=%v err=%v", item, ok, err)
		}
	}
	if _, ok, err := Decide([]string{"git:host/org/one"}, items[0], true, nil, items); err != nil || !ok {
		t.Fatalf("stable key session was not authorized: ok=%v err=%v", ok, err)
	}
	if _, ok, err := Decide([]string{"demo"}, items[0], true, nil, items[:1]); err != nil || !ok {
		t.Fatalf("unique short name was not authorized: ok=%v err=%v", ok, err)
	}
}

func TestStableRepositoryGrantNeverFallsBackToLegacyAliases(t *testing.T) {
	items := []model.Session{
		{Key: "git-alias", DeviceID: "device-a", RepoKey: "git:host/org/other",
			RepoName: "git:host/org/missing", Project: "/work/git-alias"},
		{Key: "local-alias", DeviceID: "device-b", RepoKey: "local:device-b/other",
			RepoName: "demo", Project: "local:device-b/work/missing"},
	}
	for _, grant := range []string{"git:host/org/missing", "local:device-b/work/missing"} {
		if got := FilterSessions(items, []string{grant}); len(got) != 0 {
			t.Fatalf("stable grant %q fell back to aliases: %+v", grant, got)
		}
	}
}

func TestNormalizeRepos(t *testing.T) {
	if _, err := NormalizeRepos(nil); err == nil {
		t.Fatal("empty grant must fail")
	}
	if _, err := NormalizeRepos([]string{"*", "alpha"}); err == nil {
		t.Fatal("mixed wildcard must fail")
	}
	got, err := NormalizeRepos([]string{"*"})
	if err != nil || len(got) != 1 || got[0] != "*" {
		t.Fatalf("wildcard = %v %v", got, err)
	}
}

func openAuthStore(t *testing.T) *hubdb.Store {
	t.Helper()
	store, err := hubdb.Open(filepath.Join(t.TempDir(), "hub", "agentrepo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func openService(t *testing.T) *Service {
	t.Helper()
	svc, err := OpenHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}
