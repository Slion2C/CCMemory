package hubdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// HashToken is the only form of a bearer token, pairing code or device token
// that is written to SQLite.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// AuthRecord is one stored browser session or scoped access token.
type AuthRecord struct {
	ID           string
	Label        string
	Admin        bool
	AllowedRepos []string
	ExpiresAt    time.Time
}

// NewAuthSession is the insert shape. TokenHash is hex(sha256(token)).
type NewAuthSession struct {
	ID           string
	TokenHash    string
	Label        string
	Admin        bool
	AllowedRepos []string
	ExpiresAt    time.Time
}

// InsertAuthSession stores a session. The raw token never reaches this method.
func (s *Store) InsertAuthSession(ctx context.Context, in NewAuthSession) error {
	repos, err := encodeRepos(in.AllowedRepos)
	if err != nil {
		return err
	}
	_, err = s.write.ExecContext(ctx, `
		INSERT INTO auth_sessions (
			id, token_hash, label, is_admin, allowed_repos, created_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)
	`, in.ID, in.TokenHash, in.Label, boolInt(in.Admin), repos, stamp(time.Now()), stamp(in.ExpiresAt))
	if err != nil {
		return fmt.Errorf("无法保存登录会话：%w", err)
	}
	return nil
}

// FindAuthSession returns a session that is still valid at now. Revoked and
// expired rows are not found.
func (s *Store) FindAuthSession(ctx context.Context, tokenHash string, now time.Time) (AuthRecord, bool, error) {
	var rec AuthRecord
	var admin int
	var repos string
	var expires string
	err := s.write.QueryRowContext(ctx, `
		SELECT id, label, is_admin, allowed_repos, expires_at
		FROM auth_sessions
		WHERE token_hash = ? AND revoked_at IS NULL AND expires_at > ?
	`, tokenHash, stamp(now)).Scan(&rec.ID, &rec.Label, &admin, &repos, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthRecord{}, false, nil
	}
	if err != nil {
		return AuthRecord{}, false, fmt.Errorf("无法读取登录会话：%w", err)
	}
	parsed, err := decodeRepos(repos)
	if err != nil {
		return AuthRecord{}, false, err
	}
	rec.Admin = admin != 0
	rec.AllowedRepos = parsed
	rec.ExpiresAt, err = parseStamp(expires)
	if err != nil {
		return AuthRecord{}, false, err
	}
	return rec, true, nil
}

// RevokeAuthSession marks the session revoked. A missing or already revoked
// token is not an error: logout must be idempotent.
func (s *Store) RevokeAuthSession(ctx context.Context, tokenHash string) error {
	_, err := s.write.ExecContext(ctx, `
		UPDATE auth_sessions SET revoked_at = ?
		WHERE token_hash = ? AND revoked_at IS NULL
	`, stamp(time.Now()), tokenHash)
	if err != nil {
		return fmt.Errorf("无法注销登录会话：%w", err)
	}
	return nil
}

func encodeRepos(repos []string) (string, error) {
	if repos == nil {
		repos = []string{}
	}
	body, err := json.Marshal(repos)
	if err != nil {
		return "", fmt.Errorf("无法编码仓库范围：%w", err)
	}
	return string(body), nil
}

func decodeRepos(raw string) ([]string, error) {
	if raw == "" {
		return []string{}, nil
	}
	var repos []string
	if err := json.Unmarshal([]byte(raw), &repos); err != nil {
		return nil, fmt.Errorf("仓库范围已损坏：%w", err)
	}
	if repos == nil {
		repos = []string{}
	}
	return repos, nil
}
