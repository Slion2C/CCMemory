package hubdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/gitmeta"
)

// Annotations returns every stored management attribute.
func (s *Store) Annotations(ctx context.Context) (map[string]model.Annotation, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT session_key, title, favorite, hidden FROM annotations`)
	if err != nil {
		return nil, fmt.Errorf("无法读取管理属性：%w", err)
	}
	defer rows.Close()
	out := map[string]model.Annotation{}
	for rows.Next() {
		var key, title string
		var favorite, hidden int
		if err := rows.Scan(&key, &title, &favorite, &hidden); err != nil {
			return nil, err
		}
		out[key] = model.Annotation{Title: title, Favorite: favorite != 0, Hidden: hidden != 0}
	}
	return out, rows.Err()
}

// Annotation returns one attribute. A missing row is the zero annotation.
func (s *Store) Annotation(ctx context.Context, key string) (model.Annotation, error) {
	var title string
	var favorite, hidden int
	err := s.read.QueryRowContext(ctx, `
		SELECT title, favorite, hidden FROM annotations WHERE session_key = ?
	`, key).Scan(&title, &favorite, &hidden)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Annotation{}, nil
	}
	if err != nil {
		return model.Annotation{}, fmt.Errorf("无法读取管理属性：%w", err)
	}
	return model.Annotation{Title: title, Favorite: favorite != 0, Hidden: hidden != 0}, nil
}

// SetAnnotation inserts, replaces, or deletes one attribute. The zero value
// deletes the row, matching the M1.0 rule that an empty override restores the
// native title.
func (s *Store) SetAnnotation(ctx context.Context, key string, a model.Annotation) error {
	if a == (model.Annotation{}) {
		if _, err := s.write.ExecContext(ctx, `DELETE FROM annotations WHERE session_key = ?`, key); err != nil {
			return fmt.Errorf("无法清除管理属性：%w", err)
		}
		return nil
	}
	_, err := s.write.ExecContext(ctx, `
		INSERT INTO annotations (session_key, title, favorite, hidden, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			title = excluded.title,
			favorite = excluded.favorite,
			hidden = excluded.hidden,
			updated_at = excluded.updated_at
	`, key, a.Title, boolInt(a.Favorite), boolInt(a.Hidden), now())
	if err != nil {
		return fmt.Errorf("无法保存管理属性：%w", err)
	}
	return nil
}

// ReplaceDirectory atomically replaces one device's scanned sessions and roots.
// Annotations are not touched.
func (s *Store) ReplaceDirectory(ctx context.Context, deviceID string, items []model.Session, roots []model.Root, workspaces ...[]model.RepoWorkspace) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// History is keyed by device/session, while repository ownership lives on
	// the session snapshot. Clear history and its cursor for removed or
	// rebound sessions in this same transaction, so a restricted reader cannot
	// observe a new repository row with an old repository's history.
	oldRepos := map[string]string{}
	rows, err := tx.QueryContext(ctx, `SELECT session_key, repo_key FROM sessions WHERE device_id = ?`, deviceID)
	if err != nil {
		return fmt.Errorf("无法读取旧会话归属：%w", err)
	}
	for rows.Next() {
		var key, repoKey string
		if err := rows.Scan(&key, &repoKey); err != nil {
			_ = rows.Close()
			return fmt.Errorf("无法读取旧会话归属：%w", err)
		}
		oldRepos[key] = repoKey
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("无法读取旧会话归属：%w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("无法读取旧会话归属：%w", err)
	}
	newRepos := make(map[string]string, len(items))
	for _, item := range items {
		newRepos[item.Key] = item.RepoKey
	}
	for key, oldRepo := range oldRepos {
		newRepo, stillPresent := newRepos[key]
		if stillPresent && oldRepo == newRepo {
			continue
		}
		for _, table := range []string{"session_messages", "session_sync_cursors"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE device_id = ? AND session_key = ?", deviceID, key); err != nil {
				return fmt.Errorf("无法清理会话历史：%w", err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE device_id = ?`, deviceID); err != nil {
		return fmt.Errorf("无法更新会话目录：%w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM scan_roots WHERE device_id = ?`, deviceID); err != nil {
		return fmt.Errorf("无法更新扫描根：%w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_workspaces WHERE device_id = ?`, deviceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO device_snapshots (device_id, received_at) VALUES (?, ?)
		ON CONFLICT(device_id) DO UPDATE SET received_at = excluded.received_at
	`, deviceID, now()); err != nil {
		return err
	}
	if len(workspaces) > 0 {
		for _, w := range workspaces[0] {
			w.DeviceID = deviceID
			w.RemoteURL = gitmeta.SanitizedRemote(w.RemoteURL)
			body, err := json.Marshal(w)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO device_workspaces (device_id,cwd,repo_key,observation_json) VALUES (?,?,?,?)`, deviceID, w.CWD, w.RepoKey, string(body)); err != nil {
				return err
			}
		}
	}
	for _, item := range items {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (
				device_id, session_key, agent, native_id, title, cwd, project,
				updated_at, size, file_path, home, repo_key, repo_name, local_only
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, deviceID, item.Key, item.Agent, item.ID, item.Title, item.CWD, item.Project,
			item.Updated.UTC().Format(time.RFC3339Nano), item.Size, item.File, item.Home, item.RepoKey, item.RepoName, boolInt(item.LocalOnly)); err != nil {
			return fmt.Errorf("无法写入会话目录：%w", err)
		}
	}
	for _, root := range roots {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO scan_roots (device_id, agent, home) VALUES (?, ?, ?)
		`, deviceID, root.Agent, root.Home); err != nil {
			return fmt.Errorf("无法写入扫描根：%w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("无法提交会话目录：%w", err)
	}
	return nil
}

// ListSessions returns one device's persisted directory, newest first.
func (s *Store) ListSessions(ctx context.Context, deviceID string) ([]model.Session, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT session_key, agent, native_id, title, cwd, project, updated_at, size, file_path, home, repo_key, repo_name, local_only
		FROM sessions WHERE device_id = ?
	`, deviceID)
	if err != nil {
		return nil, fmt.Errorf("无法读取会话目录：%w", err)
	}
	defer rows.Close()
	out := []model.Session{}
	for rows.Next() {
		item, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		item = gitmeta.EnsureLocalSessionIdentity(deviceID, item)
		item.SyncKey = item.Key
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortSessions(out)
	return out, nil
}

// DeviceSnapshotProvided reports whether a runner has submitted at least one
// complete workspace snapshot, including an intentionally empty one.
func (s *Store) DeviceSnapshotProvided(ctx context.Context, deviceID string) (bool, error) {
	var one int
	err := s.read.QueryRowContext(ctx, `SELECT 1 FROM device_snapshots WHERE device_id = ?`, deviceID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("无法读取设备快照状态：%w", err)
	}
	return one == 1, nil
}

// DeviceSnapshotStates returns the devices that have submitted a complete
// snapshot in their current pairing generation. Pairing removes the marker,
// so an absent id means the new generation has not reported yet.
func (s *Store) DeviceSnapshotStates(ctx context.Context) (map[string]bool, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT device_id FROM device_snapshots`)
	if err != nil {
		return nil, fmt.Errorf("无法读取设备快照状态：%w", err)
	}
	defer rows.Close()
	states := map[string]bool{}
	for rows.Next() {
		var deviceID string
		if err := rows.Scan(&deviceID); err != nil {
			return nil, err
		}
		states[deviceID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return states, nil
}

// Session returns one persisted directory entry.
func (s *Store) Session(ctx context.Context, deviceID, key string) (model.Session, bool, error) {
	row := s.read.QueryRowContext(ctx, `
		SELECT session_key, agent, native_id, title, cwd, project, updated_at, size, file_path, home, repo_key, repo_name, local_only
		FROM sessions WHERE device_id = ? AND session_key = ?
	`, deviceID, key)
	item, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Session{}, false, nil
	}
	if err != nil {
		return model.Session{}, false, fmt.Errorf("无法读取会话：%w", err)
	}
	item = gitmeta.EnsureLocalSessionIdentity(deviceID, item)
	return item, true, nil
}

// Roots returns the scan roots last stored for a device.
func (s *Store) Roots(ctx context.Context, deviceID string) ([]model.Root, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT agent, home FROM scan_roots WHERE device_id = ? ORDER BY agent
	`, deviceID)
	if err != nil {
		return nil, fmt.Errorf("无法读取扫描根：%w", err)
	}
	defer rows.Close()
	var out []model.Root
	for rows.Next() {
		var root model.Root
		if err := rows.Scan(&root.Agent, &root.Home); err != nil {
			return nil, err
		}
		out = append(out, root)
	}
	return out, rows.Err()
}

// ImportAnnotations copies a legacy metadata.json map into SQLite once.
// A later call with the same path and status imported does not overwrite
// attributes the user has since changed in SQLite. The JSON file itself is
// never written here.
func (s *Store) ImportAnnotations(ctx context.Context, path, checksum string, data map[string]model.Annotation) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM legacy_metadata_imports WHERE path = ?`, path).Scan(&status)
	if err == nil && status == "imported" {
		return tx.Commit()
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("无法读取导入记录：%w", err)
	}
	for key, a := range data {
		if a == (model.Annotation{}) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO annotations (session_key, title, favorite, hidden, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(session_key) DO NOTHING
		`, key, a.Title, boolInt(a.Favorite), boolInt(a.Hidden), now()); err != nil {
			return fmt.Errorf("无法导入管理属性：%w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO legacy_metadata_imports (path, checksum, status, detail, imported_at)
		VALUES (?, ?, 'imported', '', ?)
		ON CONFLICT(path) DO UPDATE SET
			checksum = excluded.checksum,
			status = 'imported',
			detail = '',
			imported_at = excluded.imported_at
	`, path, checksum, now()); err != nil {
		return fmt.Errorf("无法记录管理属性导入：%w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("无法提交管理属性导入：%w", err)
	}
	return nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanSession(row scanner, extra ...any) (model.Session, error) {
	var item model.Session
	var updated string
	dest := []any{
		&item.Key, &item.Agent, &item.ID, &item.Title, &item.CWD, &item.Project,
		&updated, &item.Size, &item.File, &item.Home, &item.RepoKey, &item.RepoName, &item.LocalOnly,
	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return model.Session{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return model.Session{}, fmt.Errorf("会话时间无效：%w", err)
	}
	item.Updated = t
	return item, nil
}

func sortSessions(out []model.Session) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Updated.Equal(out[j].Updated) {
			return out[i].Key < out[j].Key
		}
		return out[i].Updated.After(out[j].Updated)
	})
}
