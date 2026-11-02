package auth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	. "agentrepo/internal/auth"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/testsupport"
)

func TestPasswordAndTokenLogin(t *testing.T) {
	auth := NewAuthenticator(testsupport.OpenAuthStore(t), "correct-horse")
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
	items := []sessions.Session{{Key: "a", Project: "alpha"}, {Key: "b", Project: "beta"}}
	filtered := sessions.FilterSessions(items, scoped)
	if len(filtered) != 1 || filtered[0].Key != "a" {
		t.Fatalf("filtered = %+v", filtered)
	}
	if got := sessions.FilterSessions(items, full); len(got) != 2 {
		t.Fatalf("full grant = %+v", got)
	}

	_, ok, err := sessions.Decide(scoped, sessions.Session{}, false, nil)
	if ok || !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing scoped = ok %v err %v", ok, err)
	}
	_, ok, err = sessions.Decide(scoped, sessions.Session{Project: "beta"}, true, nil)
	if ok || !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign scoped = ok %v err %v", ok, err)
	}
	item, ok, err := sessions.Decide(scoped, sessions.Session{Project: "alpha", Key: "a"}, true, nil)
	if err != nil || !ok || item.Key != "a" {
		t.Fatalf("allowed = %+v %v %v", item, ok, err)
	}
	_, ok, err = sessions.Decide(full, sessions.Session{}, false, nil)
	if ok || err != nil {
		t.Fatalf("missing admin = ok %v err %v", ok, err)
	}

	svc := testsupport.OpenService(t)
	if _, _, err := svc.Authorize(scoped, "missing"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("service authorize = %v", err)
	}
	listed, _, err := svc.SessionsFor(scoped)
	if err != nil || len(listed) != 0 {
		t.Fatalf("empty scoped list = %+v %v", listed, err)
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
