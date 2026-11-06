package auth_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	. "agentrepo/internal/auth"
	"agentrepo/internal/testsupport"
)

func TestAccessAndBrowserKindsAndParentRevocation(t *testing.T) {
	ctx := context.Background()
	store := testsupport.OpenAuthStore(t)
	a := NewAuthenticator(store, "admin-password")
	issued, err := a.IssueAccessToken(ctx, "limited", []string{"git:host/org/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(issued.Token, "art_") || issued.Metadata.Status != "active" || issued.Metadata.ID == "" {
		t.Fatal("access issuance did not provide the typed one-time credential")
	}
	record, ok, err := store.FindAuthSession(ctx, HashToken(issued.Token), time.Now())
	if err != nil || !ok || record.Kind != KindAccess || !record.CreatedAt.Equal(issued.Metadata.CreatedAt) || !record.ExpiresAt.Equal(issued.Metadata.ExpiresAt) {
		t.Fatalf("stored metadata mismatch: ok=%v err=%v", ok, err)
	}
	if issued.Metadata.ExpiresAt.Sub(issued.Metadata.CreatedAt) != SessionTTL {
		t.Fatal("issuance timestamps were not derived from one core timestamp")
	}
	first, principal, err := a.LoginToken(ctx, issued.Token)
	if err != nil || !strings.HasPrefix(first, "ars_") || principal.Kind != KindBrowser || principal.Admin || !principal.ExpiresAt.Equal(issued.Metadata.ExpiresAt) {
		t.Fatalf("browser issuance/capped lifetime failed: err=%v", err)
	}
	second, _, err := a.LoginToken(ctx, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.LoginToken(ctx, first); !errors.Is(err, ErrLoginFailed) {
		t.Fatal("a browser session must not be a login root")
	}
	if err := a.Logout(ctx, issued.Token); err != nil {
		t.Fatal(err)
	}
	if p, err := a.Authenticate(ctx, issued.Token); err != nil || !p.Authenticated {
		t.Fatal("logout must not revoke an access root")
	}
	if err := a.Logout(ctx, first); err != nil {
		t.Fatal(err)
	}
	if p, err := a.Authenticate(ctx, first); err != nil || p.Authenticated {
		t.Fatal("browser logout did not invalidate only that browser")
	}
	for _, token := range []string{issued.Token, second} {
		if p, err := a.Authenticate(ctx, token); err != nil || !p.Authenticated {
			t.Fatal("browser logout affected parent/sibling")
		}
	}
	if err := a.RevokeAccessToken(ctx, principal.ID); !errors.Is(err, ErrTokenNotFound) {
		t.Fatal("browser IDs must not be revocable as access roots")
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := a.RevokeAccessToken(ctx, issued.Metadata.ID); err != nil {
			t.Fatal(err)
		}
	}
	for _, token := range []string{issued.Token, first, second} {
		if p, err := a.Authenticate(ctx, token); err != nil || p.Authenticated {
			t.Fatal("revoked access root/child still authenticates")
		}
	}
	if _, _, err := a.LoginToken(ctx, issued.Token); !errors.Is(err, ErrLoginFailed) {
		t.Fatal("revoked parent accepted a new child")
	}
	if err := a.RevokeAccessToken(ctx, "missing-access-id"); !errors.Is(err, ErrTokenNotFound) {
		t.Fatal("unknown access root must return the sentinel")
	}
}

func TestTokenPrefixMustCorrespondToStoredKind(t *testing.T) {
	ctx := context.Background()
	store := testsupport.OpenAuthStore(t)
	a := NewAuthenticator(store, "password")
	now := time.Now().UTC().Add(-time.Minute)
	for index, test := range []struct {
		prefix string
		kind   string
		admin  bool
	}{
		{prefix: "ars_", kind: KindAccess},
		{prefix: "art_", kind: KindBrowser, admin: true},
	} {
		raw, hash, err := NewPrefixedToken(test.prefix)
		if err != nil {
			t.Fatal(err)
		}
		id := strings.Repeat(string(rune('a'+index)), 32)
		if err := store.InsertAuthSession(ctx, NewAuthSession{ID: id, TokenHash: hash, Label: "wrong prefix",
			Kind: test.kind, Admin: test.admin, AllowedRepos: []string{"*"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if p, err := a.Authenticate(ctx, raw); err != nil || p.Authenticated {
			t.Fatal("mismatched prefix-kind correspondence was accepted")
		}
		if _, _, err := a.LoginToken(ctx, raw); !errors.Is(err, ErrLoginFailed) {
			t.Fatal("mismatched prefix was accepted for login")
		}
	}
	adminCookie, p, err := a.LoginPassword(ctx, "password")
	if err != nil || !p.Admin || p.Kind != KindBrowser || p.ExpiresAt.IsZero() {
		t.Fatal("password login must create an expiring admin browser")
	}
	if _, _, err := a.LoginToken(ctx, adminCookie); !errors.Is(err, ErrLoginFailed) {
		t.Fatal("admin browser must not be an access token")
	}
}

func TestChildExpiryCapsToShortParentLifetime(t *testing.T) {
	ctx := context.Background()
	store := testsupport.OpenAuthStore(t)
	a := NewAuthenticator(store, "")
	raw, hash, err := NewPrefixedToken("art_")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expires := now.Add(10 * time.Minute)
	if err := store.InsertAuthSession(ctx, NewAuthSession{ID: "short-parent", TokenHash: hash,
		Kind: KindAccess, AllowedRepos: []string{"alpha"}, CreatedAt: now.Add(-time.Minute), ExpiresAt: expires}); err != nil {
		t.Fatal(err)
	}
	cookie, p, err := a.LoginToken(ctx, raw)
	if err != nil || !p.ExpiresAt.Equal(expires) {
		t.Fatal("child lifetime exceeded or changed parent expiry")
	}
	if _, ok, err := store.FindAuthSession(ctx, HashToken(cookie), expires); err != nil || ok {
		t.Fatal("expired parent/child remained valid at exact boundary")
	}
}

func TestTokenMetadataPaginationAndNoCredentialMaterial(t *testing.T) {
	ctx := context.Background()
	store := testsupport.OpenAuthStore(t)
	a := NewAuthenticator(store, "password")
	created := time.Now().UTC().Add(-time.Hour)
	var rawTokens []string
	for _, id := range []string{"token-a", "token-c", "token-b"} {
		raw, hash, err := NewPrefixedToken("art_")
		if err != nil {
			t.Fatal(err)
		}
		rawTokens = append(rawTokens, raw)
		if err := store.InsertAuthSession(ctx, NewAuthSession{ID: id, TokenHash: hash, Kind: KindAccess,
			Label: id, AllowedRepos: []string{"alpha"}, CreatedAt: created, ExpiresAt: created.Add(2 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	browser, _, err := a.LoginPassword(ctx, "password")
	if err != nil {
		t.Fatal(err)
	}
	first, err := a.ListAccessTokens(ctx, "", 2)
	if err != nil || len(first.Tokens) != 2 || first.NextCursor == "" || first.Tokens[0].ID != "token-c" || first.Tokens[1].ID != "token-b" {
		t.Fatalf("unstable first page: %+v %v", first, err)
	}
	second, err := a.ListAccessTokens(ctx, first.NextCursor, 2)
	if err != nil || len(second.Tokens) != 1 || second.Tokens[0].ID != "token-a" || second.NextCursor != "" {
		t.Fatalf("unstable second page: %+v %v", second, err)
	}
	body, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range append(rawTokens, browser) {
		if strings.Contains(string(body), raw) || strings.Contains(string(body), HashToken(raw)) {
			t.Fatal("metadata exposed raw credentials or hashes")
		}
	}
	for _, forbidden := range []string{"\"token\"", "token_hash", "parent_token_id", "ars_", "art_"} {
		if strings.Contains(string(body), forbidden) {
			t.Fatal("metadata page exposed a credential-only field")
		}
	}
	for _, limit := range []int{-1, 101} {
		if _, err := a.ListAccessTokens(ctx, "", limit); !errors.Is(err, ErrInvalidTokenPage) {
			t.Fatal("invalid limit accepted")
		}
	}
	for _, cursor := range []string{"not-base64?", strings.Repeat("a", 513), base64.RawURLEncoding.EncodeToString([]byte(`{"v":2,"createdAt":"2026-01-01T00:00:00Z","id":"a"}`))} {
		if _, err := a.ListAccessTokens(ctx, cursor, 2); !errors.Is(err, ErrInvalidTokenPage) {
			t.Fatal("invalid cursor accepted")
		}
	}
}

func TestTokenListStatusesAndEmptyShape(t *testing.T) {
	ctx := context.Background()
	store := testsupport.OpenAuthStore(t)
	a := NewAuthenticator(store, "")
	empty, err := a.ListAccessTokens(ctx, "", 0)
	if err != nil || empty.Tokens == nil || len(empty.Tokens) != 0 || empty.NextCursor != "" {
		t.Fatal("empty list must serialize as tokens []")
	}
	issued, err := a.IssueAccessToken(ctx, "revoked", []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RevokeAccessToken(ctx, issued.Metadata.ID); err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Hour)
	if err := store.InsertAuthSession(ctx, NewAuthSession{ID: "expired-root", TokenHash: HashToken("art_expired"),
		Kind: KindAccess, AllowedRepos: []string{"alpha"}, CreatedAt: past.Add(-time.Hour), ExpiresAt: past}); err != nil {
		t.Fatal(err)
	}
	page, err := a.ListAccessTokens(ctx, "", 50)
	if err != nil || len(page.Tokens) != 2 {
		t.Fatal("status page failed")
	}
	states := map[string]string{}
	for _, item := range page.Tokens {
		states[item.ID] = item.Status
		if item.Status == "revoked" && item.RevokedAt == nil {
			t.Fatal("revoked status lacks audit timestamp")
		}
	}
	if states[issued.Metadata.ID] != "revoked" || states["expired-root"] != "expired" {
		t.Fatal("metadata status precedence is wrong")
	}
}

type pausedChildStore struct {
	Store
	ready   chan struct{}
	proceed chan struct{}
}

func (s *pausedChildStore) InsertAuthSession(ctx context.Context, in NewAuthSession) error {
	if in.ParentTokenID != "" {
		close(s.ready)
		select {
		case <-s.proceed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Store.InsertAuthSession(ctx, in)
}

func TestRevokeBetweenParentLookupAndChildInsertFailsClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := testsupport.OpenAuthStore(t)
	rootAuth := NewAuthenticator(store, "")
	issued, err := rootAuth.IssueAccessToken(ctx, "racy", []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}
	paused := &pausedChildStore{Store: store, ready: make(chan struct{}), proceed: make(chan struct{})}
	childAuth := NewAuthenticator(paused, "")
	result := make(chan error, 1)
	go func() {
		_, _, err := childAuth.LoginToken(ctx, issued.Token)
		result <- err
	}()
	select {
	case <-paused.ready:
	case <-ctx.Done():
		t.Fatal("login did not reach parent-dependent insert")
	}
	if err := rootAuth.RevokeAccessToken(ctx, issued.Metadata.ID); err != nil {
		t.Fatal(err)
	}
	close(paused.proceed)
	select {
	case err := <-result:
		if !errors.Is(err, ErrLoginFailed) {
			t.Fatalf("revoked parent insert = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("login did not finish")
	}
	if p, err := rootAuth.Authenticate(ctx, issued.Token); err != nil || p.Authenticated {
		t.Fatal("root revocation was not effective")
	}
}
