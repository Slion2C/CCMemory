package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	auth "agentrepo/internal/auth"
)

func insertAccessFixture(t *testing.T, s *Store, id string, created, expires time.Time) auth.NewAuthSession {
	t.Helper()
	in := auth.NewAuthSession{ID: id, TokenHash: auth.HashToken("art_" + id), Label: id,
		Kind: auth.KindAccess, AllowedRepos: []string{"git:host/org/repo"}, CreatedAt: created, ExpiresAt: expires}
	if err := s.InsertAuthSession(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	return in
}

func browserFixture(root auth.NewAuthSession, id string, created time.Time) auth.NewAuthSession {
	return auth.NewAuthSession{ID: id, TokenHash: auth.HashToken("ars_" + id), Kind: auth.KindBrowser,
		ParentTokenID: root.ID, Label: "browser", AllowedRepos: append([]string(nil), root.AllowedRepos...),
		CreatedAt: created, ExpiresAt: root.ExpiresAt}
}

func TestAuthChildInsertRejectsInvalidKindOrParentGrant(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	root := insertAccessFixture(t, s, "root", now.Add(-time.Hour), now.Add(time.Hour))
	for _, test := range []struct {
		name string
		edit func(*auth.NewAuthSession)
	}{
		{name: "missing kind", edit: func(in *auth.NewAuthSession) { in.Kind = "" }},
		{name: "legacy", edit: func(in *auth.NewAuthSession) { in.Kind = auth.KindLegacy }},
		{name: "invalid", edit: func(in *auth.NewAuthSession) { in.Kind = "other" }},
		{name: "missing timestamp", edit: func(in *auth.NewAuthSession) { in.CreatedAt = time.Time{} }},
		{name: "orphan", edit: func(in *auth.NewAuthSession) { in.ParentTokenID = "missing-parent" }},
		{name: "admin expansion", edit: func(in *auth.NewAuthSession) { in.Admin = true }},
		{name: "scope expansion", edit: func(in *auth.NewAuthSession) { in.AllowedRepos = []string{"*"} }},
		{name: "scope change", edit: func(in *auth.NewAuthSession) { in.AllowedRepos = []string{"git:host/org/other"} }},
		{name: "lifetime expansion", edit: func(in *auth.NewAuthSession) { in.ExpiresAt = root.ExpiresAt.Add(time.Second) }},
		{name: "before parent creation", edit: func(in *auth.NewAuthSession) { in.CreatedAt = root.CreatedAt.Add(-time.Second) }},
		{name: "nonadmin no parent", edit: func(in *auth.NewAuthSession) { in.ParentTokenID = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			child := browserFixture(root, "bad-child", now)
			test.edit(&child)
			if err := s.InsertAuthSession(ctx, child); err == nil {
				t.Fatal("invalid child was inserted")
			}
			var count int
			if err := s.write.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_sessions WHERE id='bad-child'`).Scan(&count); err != nil || count != 0 {
				t.Fatal("failed child left a row")
			}
		})
	}
	valid := browserFixture(root, "valid-child", now)
	if err := s.InsertAuthSession(ctx, valid); err != nil {
		t.Fatal(err)
	}
	grandchild := browserFixture(valid, "grandchild", now)
	if err := s.InsertAuthSession(ctx, grandchild); !errors.Is(err, auth.ErrLoginFailed) {
		t.Fatal("browser parent cannot create a browser descendant")
	}
}

func TestAuthLookupRevalidatesParentExpiryRevocationAndScope(t *testing.T) {
	ctx := context.Background()
	for _, mutation := range []string{"expiry", "revocation", "scope", "admin"} {
		t.Run(mutation, func(t *testing.T) {
			s := openTestStore(t)
			now := time.Now().UTC()
			root := insertAccessFixture(t, s, "root", now.Add(-time.Hour), now.Add(time.Hour))
			child := browserFixture(root, "child", now.Add(-time.Minute))
			if err := s.InsertAuthSession(ctx, child); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.FindAuthSession(ctx, child.TokenHash, now); err != nil || !ok {
				t.Fatal("valid child not found")
			}
			// Raw SQL is intentionally used to prove lookup does not rely solely
			// on the revocation cascade or an earlier cached principal.
			var err error
			switch mutation {
			case "expiry":
				_, err = s.write.ExecContext(ctx, `UPDATE auth_sessions SET expires_at=? WHERE id=?`, stamp(now), root.ID)
			case "revocation":
				_, err = s.write.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at=? WHERE id=?`, stamp(now), root.ID)
			case "scope":
				_, err = s.write.ExecContext(ctx, `UPDATE auth_sessions SET allowed_repos='["*"]' WHERE id=?`, root.ID)
			case "admin":
				_, err = s.write.ExecContext(ctx, `UPDATE auth_sessions SET is_admin=1 WHERE id=?`, root.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.FindAuthSession(ctx, child.TokenHash, now); err != nil || ok {
				t.Fatal("child survived invalid parent state")
			}
		})
	}
}

func TestAuthRevokeAccessRootCascadesAndLogoutCannotRevokeRoot(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	root := insertAccessFixture(t, s, "root", now.Add(-time.Hour), now.Add(time.Hour))
	child := browserFixture(root, "child", now.Add(-time.Minute))
	if err := s.InsertAuthSession(ctx, child); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeAuthSession(ctx, root.TokenHash); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.FindAuthSession(ctx, root.TokenHash, now); err != nil || !ok {
		t.Fatal("browser logout revoked an access root")
	}
	if err := s.RevokeAuthAccessToken(ctx, child.ID, now); !errors.Is(err, auth.ErrTokenNotFound) {
		t.Fatal("browser ID was accepted as access root")
	}
	for i := 0; i < 2; i++ {
		if err := s.RevokeAuthAccessToken(ctx, root.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := s.write.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_sessions WHERE id IN ('root','child') AND revoked_at IS NOT NULL`).Scan(&count); err != nil || count != 2 {
		t.Fatal("revocation did not retain and invalidate both audit rows")
	}
	if err := s.RevokeAuthAccessToken(ctx, "unknown", now); !errors.Is(err, auth.ErrTokenNotFound) {
		t.Fatal("unknown root did not return sentinel")
	}
}

func TestAuthConcurrentChildCreationAndRevocationLeavesNoActiveChildren(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	a := auth.NewAuthenticator(s, "")
	issued, err := a.IssueAccessToken(ctx, "parallel", []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	cookies := make(chan string, 8)
	failures := make(chan error, 9)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			cookie, _, err := a.LoginToken(ctx, issued.Token)
			if err != nil && !errors.Is(err, auth.ErrLoginFailed) {
				failures <- err
			}
			if cookie != "" {
				cookies <- cookie
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := a.RevokeAccessToken(ctx, issued.Metadata.ID); err != nil {
			failures <- err
		}
	}()
	close(start)
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	close(cookies)
	for cookie := range cookies {
		if p, err := a.Authenticate(ctx, cookie); err != nil || p.Authenticated {
			t.Fatal("concurrent login left an active child")
		}
	}
	var active int
	if err := s.write.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_sessions WHERE parent_token_id=? AND revoked_at IS NULL`, issued.Metadata.ID).Scan(&active); err != nil || active != 0 {
		t.Fatal("transactional revocation left unrevoked children")
	}
}

func TestAuthMigrationInvalidatesAllLegacyCredentialsButNotRunnerTokens(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-auth.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Recreate only the pre-0020 auth table. No production migration is edited.
	if _, err := s.write.ExecContext(ctx, `DROP TABLE auth_sessions`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.write.ExecContext(ctx, `CREATE TABLE auth_sessions (
		id TEXT PRIMARY KEY, token_hash TEXT NOT NULL UNIQUE, label TEXT NOT NULL DEFAULT '',
		is_admin INTEGER NOT NULL CHECK (is_admin IN (0,1)), allowed_repos TEXT NOT NULL,
		created_at TEXT NOT NULL, expires_at TEXT NOT NULL, revoked_at TEXT
	)`); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-0020 database: remove every migration at or above 20 and
	// the tables later migrations create, so reopening applies them in order.
	if _, err := s.write.ExecContext(ctx, `DROP TABLE handoffs`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.write.ExecContext(ctx, `DROP TABLE execution_approvals`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.write.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version>=20`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	oldRevoked := stamp(now.Add(-time.Hour))
	for _, item := range []struct {
		id    string
		admin int
	}{
		{id: "old-browser", admin: 1},
		{id: "old-access", admin: 0},
	} {
		if _, err := s.write.ExecContext(ctx, `INSERT INTO auth_sessions(id,token_hash,label,is_admin,allowed_repos,created_at,expires_at)
			VALUES(?,?,?,?,'["*"]',?,?)`, item.id, auth.HashToken("ars_"+item.id), item.id, item.admin, stamp(now), stamp(now.Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.write.ExecContext(ctx, `INSERT INTO auth_sessions(id,token_hash,label,is_admin,allowed_repos,created_at,expires_at,revoked_at)
		VALUES('old-revoked',?,'retained',0,'["*"]',?,?,?)`, auth.HashToken("ars_old-revoked"), stamp(now), stamp(now.Add(time.Hour)), oldRevoked); err != nil {
		t.Fatal(err)
	}
	runnerHash := auth.HashToken("device-secret-fixture")
	if _, err := s.write.ExecContext(ctx, `INSERT INTO devices(id,name,role,created_at,status,token_hash)
		VALUES('remote-runner','runner','runner',?,'active',?)`, stamp(now), runnerHash); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	var audit int
	if err := upgraded.write.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_sessions WHERE kind='legacy' AND revoked_at IS NOT NULL`).Scan(&audit); err != nil || audit != 3 {
		t.Fatal("legacy credentials were not retained and revoked")
	}
	var retained string
	if err := upgraded.write.QueryRowContext(ctx, `SELECT revoked_at FROM auth_sessions WHERE id='old-revoked'`).Scan(&retained); err != nil || retained != oldRevoked {
		t.Fatal("preexisting audit revocation was overwritten")
	}
	var status, storedHash string
	if err := upgraded.write.QueryRowContext(ctx, `SELECT status,token_hash FROM devices WHERE id='remote-runner'`).Scan(&status, &storedHash); err != nil || status != "active" || storedHash != runnerHash {
		t.Fatal("auth migration changed Runner device credentials")
	}
	for _, id := range []string{"old-browser", "old-access", "old-revoked"} {
		if _, ok, err := upgraded.FindAuthSession(ctx, auth.HashToken("ars_"+id), now); err != nil || ok {
			t.Fatal("legacy authentication remained valid")
		}
	}
	rows, err := upgraded.ListAuthAccessTokens(ctx, time.Time{}, "", 50)
	if err != nil || len(rows) != 0 {
		t.Fatal("legacy audit rows appeared in access metadata list")
	}
}

func TestAuthSchemaRejectsInvalidKindAndMissingParent(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, statement := range []string{
		`INSERT INTO auth_sessions(id,token_hash,label,is_admin,allowed_repos,created_at,expires_at,kind)
		 VALUES('invalid-kind','hash1','',0,'[]','2026','2027','invalid')`,
		`INSERT INTO auth_sessions(id,token_hash,label,is_admin,allowed_repos,created_at,expires_at,kind,parent_token_id)
		 VALUES('missing-parent','hash2','',0,'[]','2026','2027','browser','missing-root')`,
	} {
		if _, err := s.write.ExecContext(ctx, statement); err == nil {
			t.Fatal("schema accepted invalid kind/foreign key")
		}
	}
}
