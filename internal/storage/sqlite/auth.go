package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	auth "agentrepo/internal/auth"
)

// InsertAuthSession never receives raw credentials. The writer connection uses
// immediate transactions: parent checks and insertion serialize with revocation,
// including revocation performed through another Store connection to this file.
func (s *Store) InsertAuthSession(ctx context.Context, in auth.NewAuthSession) error {
	if in.ID == "" || in.TokenHash == "" || in.CreatedAt.IsZero() || !in.ExpiresAt.After(in.CreatedAt) {
		return errors.New("登录凭据字段无效")
	}
	normalized, err := auth.NormalizeRepos(in.AllowedRepos)
	if err != nil || !reflect.DeepEqual(normalized, in.AllowedRepos) {
		return errors.New("登录凭据仓库范围无效")
	}
	switch in.Kind {
	case auth.KindAccess:
		if in.Admin || in.ParentTokenID != "" {
			return errors.New("访问令牌不能拥有管理员或父凭据")
		}
	case auth.KindBrowser:
		if in.ParentTokenID == "" {
			if !in.Admin || len(in.AllowedRepos) != 1 || in.AllowedRepos[0] != "*" {
				return errors.New("无父凭据的浏览器会话只能由管理员登录创建")
			}
		} else if in.Admin {
			return auth.ErrLoginFailed
		}
	default:
		return errors.New("登录凭据种类无效")
	}
	repos, err := encodeRepos(in.AllowedRepos)
	if err != nil {
		return err
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("无法创建登录事务：%w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var parent any
	if in.ParentTokenID != "" {
		var parentRepos, parentExpires, parentCreated string
		var parentAdmin int
		err := tx.QueryRowContext(ctx, `
			SELECT allowed_repos, is_admin, created_at, expires_at FROM auth_sessions
			WHERE id = ? AND kind = 'access' AND parent_token_id IS NULL
			  AND revoked_at IS NULL AND expires_at > ?
		`, in.ParentTokenID, stamp(in.CreatedAt)).Scan(&parentRepos, &parentAdmin, &parentCreated, &parentExpires)
		if errors.Is(err, sql.ErrNoRows) {
			return auth.ErrLoginFailed
		}
		if err != nil {
			return fmt.Errorf("无法验证父访问令牌：%w", err)
		}
		created, createdErr := parseStamp(parentCreated)
		expires, expiresErr := parseStamp(parentExpires)
		if createdErr != nil || expiresErr != nil || parentAdmin != 0 || parentRepos != repos || created.After(in.CreatedAt) || in.ExpiresAt.After(expires) {
			return auth.ErrLoginFailed
		}
		parent = in.ParentTokenID
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO auth_sessions (
			id, token_hash, label, is_admin, allowed_repos, created_at, expires_at, kind, parent_token_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, in.ID, in.TokenHash, in.Label, boolInt(in.Admin), repos, stamp(in.CreatedAt), stamp(in.ExpiresAt), in.Kind, parent)
	if err != nil {
		return fmt.Errorf("无法保存登录会话：%w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("无法提交登录会话：%w", err)
	}
	return nil
}

// FindAuthSession validates the root in the same SELECT as the child. Legacy,
// revoked, expired, orphaned or scope/admin-divergent rows are never returned.
func (s *Store) FindAuthSession(ctx context.Context, tokenHash string, now time.Time) (auth.AuthRecord, bool, error) {
	var rec auth.AuthRecord
	var admin int
	var repos, created, expires string
	err := s.write.QueryRowContext(ctx, `
		SELECT a.id, a.label, a.is_admin, a.allowed_repos, a.created_at, a.expires_at,
		       a.kind, COALESCE(a.parent_token_id, '')
		FROM auth_sessions a
		LEFT JOIN auth_sessions p ON p.id = a.parent_token_id
		WHERE a.token_hash = ? AND a.revoked_at IS NULL AND a.expires_at > ? AND a.created_at <= ?
		AND (
			(a.kind = 'access' AND a.parent_token_id IS NULL AND a.is_admin = 0)
			OR (a.kind = 'browser' AND (
				(a.parent_token_id IS NULL AND a.is_admin = 1 AND a.allowed_repos = '["*"]')
				OR (a.parent_token_id IS NOT NULL AND a.is_admin = 0
					AND p.kind = 'access' AND p.parent_token_id IS NULL AND p.is_admin = 0
					AND p.revoked_at IS NULL AND p.expires_at > ? AND p.created_at <= ?
					AND a.created_at >= p.created_at AND a.expires_at <= p.expires_at
					AND a.allowed_repos = p.allowed_repos)
			))
		)
	`, tokenHash, stamp(now), stamp(now), stamp(now), stamp(now)).Scan(
		&rec.ID, &rec.Label, &admin, &repos, &created, &expires, &rec.Kind, &rec.ParentTokenID)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.AuthRecord{}, false, nil
	}
	if err != nil {
		return auth.AuthRecord{}, false, fmt.Errorf("无法读取登录会话：%w", err)
	}
	parsed, err := decodeRepos(repos)
	if err != nil {
		return auth.AuthRecord{}, false, err
	}
	normalized, err := auth.NormalizeRepos(parsed)
	if err != nil || !reflect.DeepEqual(normalized, parsed) {
		return auth.AuthRecord{}, false, nil
	}
	rec.Admin = admin != 0
	rec.AllowedRepos = parsed
	rec.CreatedAt, err = parseStamp(created)
	if err != nil {
		return auth.AuthRecord{}, false, err
	}
	rec.ExpiresAt, err = parseStamp(expires)
	if err != nil {
		return auth.AuthRecord{}, false, err
	}
	if rec.ID == "" || rec.CreatedAt.IsZero() || rec.CreatedAt.After(now) || !rec.ExpiresAt.After(now) {
		return auth.AuthRecord{}, false, nil
	}
	return rec, true, nil
}

// RevokeAuthSession is browser-only logout. Missing/non-browser rows are no-ops.
func (s *Store) RevokeAuthSession(ctx context.Context, tokenHash string) error {
	_, err := s.write.ExecContext(ctx, `
		UPDATE auth_sessions SET revoked_at = ?
		WHERE token_hash = ? AND kind = 'browser' AND revoked_at IS NULL
	`, stamp(time.Now()), tokenHash)
	if err != nil {
		return fmt.Errorf("无法注销登录会话：%w", err)
	}
	return nil
}

// ListAuthAccessTokens returns audit metadata, including expired/revoked roots.
// It never selects token_hash, browser rows, or legacy migration audit rows.
func (s *Store) ListAuthAccessTokens(ctx context.Context, afterCreatedAt time.Time, afterID string, limit int) ([]auth.TokenMetadata, error) {
	if limit < 1 || limit > 101 || (afterCreatedAt.IsZero() != (afterID == "")) {
		return nil, auth.ErrInvalidTokenPage
	}
	query := `SELECT id, label, allowed_repos, created_at, expires_at, revoked_at
		FROM auth_sessions WHERE kind = 'access' AND parent_token_id IS NULL`
	args := []any{}
	if !afterCreatedAt.IsZero() {
		query += ` AND (created_at < ? OR (created_at = ? AND id < ?))`
		args = append(args, stamp(afterCreatedAt), stamp(afterCreatedAt), afterID)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.write.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("无法列出访问令牌：%w", err)
	}
	defer rows.Close()
	out := []auth.TokenMetadata{}
	for rows.Next() {
		var item auth.TokenMetadata
		var repos, created, expires string
		var revoked sql.NullString
		if err := rows.Scan(&item.ID, &item.Label, &repos, &created, &expires, &revoked); err != nil {
			return nil, err
		}
		item.AllowedRepos, err = decodeRepos(repos)
		if err != nil {
			return nil, err
		}
		item.CreatedAt, err = parseStamp(created)
		if err != nil {
			return nil, err
		}
		item.ExpiresAt, err = parseStamp(expires)
		if err != nil {
			return nil, err
		}
		if revoked.Valid {
			value, err := parseStamp(revoked.String)
			if err != nil {
				return nil, err
			}
			item.RevokedAt = &value
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// RevokeAuthAccessToken is idempotent for an access root, and transactionally
// invalidates every browser child. Parent joins remain a second line of defense.
func (s *Store) RevokeAuthAccessToken(ctx context.Context, id string, now time.Time) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var found string
	err = tx.QueryRowContext(ctx, `SELECT id FROM auth_sessions
		WHERE id = ? AND kind = 'access' AND parent_token_id IS NULL`, id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrTokenNotFound
	}
	if err != nil {
		return fmt.Errorf("无法读取待撤销访问令牌：%w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at = COALESCE(revoked_at, ?)
		WHERE id = ? AND kind = 'access'`, stamp(now), id); err != nil {
		return fmt.Errorf("无法撤销访问令牌：%w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at = COALESCE(revoked_at, ?)
		WHERE parent_token_id = ? AND kind = 'browser'`, stamp(now), id); err != nil {
		return fmt.Errorf("无法撤销关联浏览器会话：%w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("无法提交凭据撤销：%w", err)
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
