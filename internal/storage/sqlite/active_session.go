package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"agentrepo/internal/kernel"
	"agentrepo/internal/sessions"
)

// activeSessionColumns is the persisted directory projection shared by every
// active-session read. The joined device's id, name and role follow it.
const activeSessionColumns = `s.session_key,s.agent,s.native_id,s.title,s.cwd,s.project,s.updated_at,s.size,s.file_path,s.home,s.repo_key,s.repo_name,s.local_only`

// assembleActiveSession names one persisted directory row exactly as the full
// snapshot does. Runner-scoped keys are device-prefixed; the local device keeps
// un-namespaced keys. Repository identity is backfilled for legacy rows.
func assembleActiveSession(item sessions.Session, deviceID, deviceName, role string) sessions.Session {
	item = sessions.EnsureLocalSessionIdentity(deviceID, item)
	item.DeviceID = deviceID
	item.DeviceName = deviceName
	item.SyncKey = item.Key
	if role != "local" {
		item.Key = "device:" + deviceID + ":" + item.Key
	}
	return item
}

// splitDeviceSessionKey splits a runner-scoped directory key. The sync key may
// itself contain colons, so only the first colon after the prefix separates the
// device from the native key.
func splitDeviceSessionKey(key string) (deviceID, syncKey string, ok bool) {
	const prefix = "device:"
	if !strings.HasPrefix(key, prefix) {
		return "", "", false
	}
	rest := key[len(prefix):]
	separator := strings.IndexByte(rest, ':')
	if separator <= 0 || separator == len(rest)-1 {
		return "", "", false
	}
	return rest[:separator], rest[separator+1:], true
}

// ActiveSession returns one session exactly as a directory snapshot would name
// it, without listing the directory. Only sessions of active devices are
// visible, matching the snapshot join.
func (s *Store) ActiveSession(ctx context.Context, key string) (sessions.Session, bool, error) {
	if deviceID, syncKey, ok := splitDeviceSessionKey(key); ok {
		item, found, err := s.activeSessionRow(ctx, deviceID, syncKey, false)
		if err != nil || found {
			return item, found, err
		}
	}
	return s.activeSessionRow(ctx, "", key, true)
}

// activeSessionRow reads one persisted directory row from an active device.
// local selects the un-namespaced local-device keys; otherwise deviceID and
// syncKey name a runner-scoped key.
func (s *Store) activeSessionRow(ctx context.Context, deviceID, syncKey string, local bool) (sessions.Session, bool, error) {
	var row *sql.Row
	if local {
		row = s.read.QueryRowContext(ctx, `
			SELECT `+activeSessionColumns+`,d.id,d.name,d.role
			FROM sessions s JOIN devices d ON d.id=s.device_id
			WHERE d.status='active' AND d.role='local' AND s.session_key=?
			ORDER BY s.updated_at DESC LIMIT 1
		`, syncKey)
	} else {
		row = s.read.QueryRowContext(ctx, `
			SELECT `+activeSessionColumns+`,d.id,d.name,d.role
			FROM sessions s JOIN devices d ON d.id=s.device_id
			WHERE d.status='active' AND d.role<>'local' AND s.device_id=? AND s.session_key=?
			ORDER BY s.updated_at DESC LIMIT 1
		`, deviceID, syncKey)
	}
	var id, name, role string
	item, err := scanSession(row, &id, &name, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Session{}, false, nil
	}
	if err != nil {
		return sessions.Session{}, false, fmt.Errorf("无法读取会话：%w", err)
	}
	return assembleActiveSession(item, id, name, role), true, nil
}

// RepoGrantFacts resolves the reduced alias evidence for one repository grant
// from exact lookups. It reads only rows that can affect the grant: the stable
// identity itself, rows whose display name or project path equals it, and
// legacy rows whose repository identity is derived from their working directory
// at read time. The rules match the snapshot matcher in internal/access.
func (s *Store) RepoGrantFacts(ctx context.Context, grant string) (kernel.RepoGrantFacts, error) {
	facts := kernel.RepoGrantFacts{}
	if grant == "" {
		return facts, nil
	}
	rows, err := s.read.QueryContext(ctx, `
		SELECT s.device_id,s.cwd,s.project,s.repo_key,s.repo_name
		FROM sessions s JOIN devices d ON d.id=s.device_id
		WHERE d.status='active'
			AND (s.repo_key=? OR s.repo_name=? OR s.project=? OR s.repo_key='')
	`, grant, grant, grant)
	if err != nil {
		return kernel.RepoGrantFacts{}, fmt.Errorf("无法读取仓库授权范围：%w", err)
	}
	defer rows.Close()
	nameIdentities := map[string]struct{}{}
	projectIdentities := map[string]struct{}{}
	for rows.Next() {
		var deviceID, cwd, project, repoKey, repoName string
		if err := rows.Scan(&deviceID, &cwd, &project, &repoKey, &repoName); err != nil {
			return kernel.RepoGrantFacts{}, fmt.Errorf("无法读取仓库授权范围：%w", err)
		}
		item := sessions.Session{DeviceID: deviceID, CWD: cwd, Project: project, RepoKey: repoKey, RepoName: repoName}
		item = sessions.EnsureLocalSessionIdentity(deviceID, item)
		if item.RepoKey == grant {
			facts.ExactKey = true
		}
		if item.RepoName == grant {
			nameIdentities[repoItemIdentity(item)] = struct{}{}
		}
		if item.Project == grant {
			projectIdentities[projectIdentity(item)] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return kernel.RepoGrantFacts{}, fmt.Errorf("无法读取仓库授权范围：%w", err)
	}
	facts.NameIdentities = sortedIdentityKeys(nameIdentities)
	facts.ProjectIdentities = sortedIdentityKeys(projectIdentities)
	return facts, nil
}

// repoItemIdentity is the repository identity of one directory row: the stable
// repo key, or the device-scoped project identity for a row that has none before
// legacy backfill.
func repoItemIdentity(item sessions.Session) string {
	if item.RepoKey != "" {
		return item.RepoKey
	}
	return item.DeviceID + "\x00" + item.Project
}

// projectIdentity is the device-scoped identity a legacy project path grant
// resolves against.
func projectIdentity(item sessions.Session) string {
	return item.DeviceID + "\x00" + item.RepoKey
}

func sortedIdentityKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
