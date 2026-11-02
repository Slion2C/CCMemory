package hubdb

import (
	"context"
	"encoding/json"
	"strings"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/gitmeta"
)

// DeviceRepos returns the persisted pairing scope, never a scope supplied by
// the runner. The active predicate also protects snapshot ingestion on revoke.
func (s *Store) DeviceRepos(ctx context.Context, id string) ([]string, error) {
	var raw string
	if err := s.read.QueryRowContext(ctx, `SELECT allowed_repos FROM devices WHERE id=? AND status='active' AND role='runner'`, id).Scan(&raw); err != nil {
		return nil, err
	}
	var repos []string
	err := json.Unmarshal([]byte(raw), &repos)
	return repos, err
}

// ListActiveSessions names remote keys by device, preventing cloned native
// session IDs from colliding with each other or with local terminal handles.
func (s *Store) ListActiveSessions(ctx context.Context) ([]model.Session, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT s.session_key,s.agent,s.native_id,s.title,s.cwd,s.project,s.updated_at,s.size,s.file_path,s.home,s.repo_key,s.repo_name,s.local_only,d.id,d.name,d.role FROM sessions s JOIN devices d ON d.id=s.device_id WHERE d.status='active'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Session{}
	for rows.Next() {
		var id, name, role string
		item, err := scanSession(rows, &id, &name, &role)
		if err != nil {
			return nil, err
		}
		item = gitmeta.EnsureLocalSessionIdentity(id, item)
		item.DeviceID = id
		item.DeviceName = name
		item.SyncKey = item.Key
		if role != "local" {
			item.Key = "device:" + id + ":" + item.Key
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortSessions(out)
	return out, nil
}

func (s *Store) ActiveSession(ctx context.Context, key string) (model.Session, bool, error) {
	items, err := s.ListActiveSessions(ctx)
	if err != nil {
		return model.Session{}, false, err
	}
	for _, item := range items {
		if item.Key == key {
			return item, true, nil
		}
	}
	return model.Session{}, false, nil
}

// Workspaces exposes only active devices. observation_json has already been
// sanitized at the write boundary.
func (s *Store) Workspaces(ctx context.Context) ([]model.RepoWorkspace, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT w.observation_json,d.id,d.name FROM device_workspaces w JOIN devices d ON d.id=w.device_id WHERE d.status='active' ORDER BY w.repo_key,d.id,w.cwd`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.RepoWorkspace{}
	for rows.Next() {
		var raw, id, name string
		if err := rows.Scan(&raw, &id, &name); err != nil {
			return nil, err
		}
		var w model.RepoWorkspace
		if err := json.Unmarshal([]byte(raw), &w); err != nil {
			return nil, err
		}
		w.DeviceID = id
		w.DeviceName = name
		out = append(out, w)
	}
	return out, rows.Err()
}

// NativeKey is used only for validating runner-supplied keys, which must not
// already carry another device's namespace.
func NativeKey(key string) bool { return key != "" && !strings.HasPrefix(key, "device:") }
