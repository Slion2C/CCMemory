package hubdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agentrepo/internal/model"
)

var (
	// ErrPairingRejected means the code is unknown, expired, or already used.
	// Callers must not distinguish those cases.
	ErrPairingRejected = errors.New("配对码无效或已使用")
	// ErrDeviceNotFound means the id is not a runner device.
	ErrDeviceNotFound = errors.New("设备不存在")
	// ErrLocalDevice means a runner tried to claim the catalog device row.
	ErrLocalDevice = errors.New("不能覆盖本机设备")
)

// InsertPairingToken stores a one-time code. tokenHash is hex(sha256(token)).
func (s *Store) InsertPairingToken(ctx context.Context, id, tokenHash, deviceName string, repos []string, expiresAt time.Time) error {
	encoded, err := encodeRepos(repos)
	if err != nil {
		return err
	}
	_, err = s.write.ExecContext(ctx, `
		INSERT INTO pairing_tokens (
			id, token_hash, device_name, allowed_repos, created_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?)
	`, id, tokenHash, deviceName, encoded, stamp(time.Now()), stamp(expiresAt))
	if err != nil {
		return fmt.Errorf("无法保存配对码：%w", err)
	}
	return nil
}

// RedeemPairingToken consumes a code and upserts the runner device in one
// transaction. A concurrent second redeem sees used_at and fails.
func (s *Store) RedeemPairingToken(ctx context.Context, tokenHash string, device model.Device, newTokenHash string) error {
	if tokenHash == "" || newTokenHash == "" || device.ID == "" {
		return ErrPairingRejected
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var deviceName, expiresRaw, reposRaw string
	var used sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT device_name, allowed_repos, expires_at, used_at
		FROM pairing_tokens WHERE token_hash = ?
	`, tokenHash).Scan(&deviceName, &reposRaw, &expiresRaw, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPairingRejected
	}
	if err != nil {
		return fmt.Errorf("无法读取配对码：%w", err)
	}
	if used.Valid && used.String != "" {
		return ErrPairingRejected
	}
	expires, err := parseStamp(expiresRaw)
	if err != nil || !expires.After(time.Now()) {
		return ErrPairingRejected
	}

	var role string
	err = tx.QueryRowContext(ctx, `SELECT role FROM devices WHERE id = ?`, device.ID).Scan(&role)
	switch {
	case err == nil && role == "local":
		return ErrLocalDevice
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("无法读取设备：%w", err)
	}

	now := stamp(time.Now())
	res, err := tx.ExecContext(ctx, `
		UPDATE pairing_tokens SET used_at = ?, used_device_id = ?
		WHERE token_hash = ? AND used_at IS NULL
	`, now, device.ID, tokenHash)
	if err != nil {
		return fmt.Errorf("无法核销配对码：%w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPairingRejected
	}

	if device.Name == "" {
		device.Name = deviceName
	}
	if device.Name == "" {
		device.Name = "设备"
	}
	repos, err := decodeRepos(reposRaw)
	if err != nil {
		return err
	}
	encodedRepos, err := encodeRepos(repos)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO devices (
			id, name, role, created_at, status, token_hash, runtime_id,
			os, arch, hostname, capabilities_json, last_seen_at, revoked_at,
			allowed_repos
		) VALUES (?, ?, 'runner', ?, 'active', ?, ?, ?, ?, ?, ?, ?, NULL, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			status = 'active',
			token_hash = excluded.token_hash,
			runtime_id = excluded.runtime_id,
			os = excluded.os,
			arch = excluded.arch,
			hostname = excluded.hostname,
			capabilities_json = excluded.capabilities_json,
			last_seen_at = excluded.last_seen_at,
			revoked_at = NULL,
			allowed_repos = excluded.allowed_repos
	`, device.ID, device.Name, now, newTokenHash, device.RuntimeID,
		device.OS, device.Arch, device.Hostname, capabilitiesJSON(device.Capabilities), now,
		encodedRepos)
	if err != nil {
		return fmt.Errorf("无法登记设备：%w", err)
	}
	for _, table := range []string{"sessions", "scan_roots", "device_workspaces", "device_snapshots", "session_messages", "session_sync_cursors", "hub_events"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE device_id = ?", device.ID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("无法提交设备配对：%w", err)
	}
	return nil
}

// DeviceByToken loads an active runner by its token hash.
func (s *Store) DeviceByToken(ctx context.Context, tokenHash string) (model.Device, bool, error) {
	if tokenHash == "" {
		return model.Device{}, false, nil
	}
	row := s.write.QueryRowContext(ctx, `
		SELECT id, name, role, status, runtime_id, os, arch, hostname,
			capabilities_json, last_seen_at, revoked_at, created_at, allowed_repos
		FROM devices
		WHERE token_hash = ? AND status = 'active'
	`, tokenHash)
	device, err := scanDevice(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Device{}, false, nil
	}
	if err != nil {
		return model.Device{}, false, fmt.Errorf("无法读取设备：%w", err)
	}
	return device, true, nil
}

// ListRunnerDevices returns paired runners, oldest first. The local catalog
// device is not a runner and is omitted.
func (s *Store) ListRunnerDevices(ctx context.Context) ([]model.Device, error) {
	rows, err := s.write.QueryContext(ctx, `
		SELECT id, name, role, status, runtime_id, os, arch, hostname,
			capabilities_json, last_seen_at, revoked_at, created_at, allowed_repos
		FROM devices
		WHERE role = 'runner'
		ORDER BY created_at, id
	`)
	if err != nil {
		return nil, fmt.Errorf("无法读取设备列表：%w", err)
	}
	defer rows.Close()
	out := []model.Device{}
	for rows.Next() {
		device, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, device)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// RevokeDevice marks a runner revoked and clears its token hash so a later
// heartbeat cannot authenticate it. Revoking an already revoked device succeeds.
func (s *Store) RevokeDevice(ctx context.Context, id string) error {
	res, err := s.write.ExecContext(ctx, `
		UPDATE devices
		SET status = 'revoked', token_hash = NULL, revoked_at = ?
		WHERE id = ? AND role = 'runner' AND status = 'active'
	`, stamp(time.Now()), id)
	if err != nil {
		return fmt.Errorf("无法撤销设备：%w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	var status string
	err = s.write.QueryRowContext(ctx, `
		SELECT status FROM devices WHERE id = ? AND role = 'runner'
	`, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDeviceNotFound
	}
	if err != nil {
		return fmt.Errorf("无法读取设备：%w", err)
	}
	return nil
}

// TouchDevice updates presence for an active device. The status predicate is
// what stops an in-flight heartbeat from resurrecting a revoked device.
// capabilitiesJSON empty leaves the stored summary unchanged.
func (s *Store) TouchDevice(ctx context.Context, id, runtimeID, osName, arch, hostname, capabilities string) (bool, error) {
	res, err := s.write.ExecContext(ctx, `
		UPDATE devices SET
			runtime_id = CASE WHEN ? <> '' THEN ? ELSE runtime_id END,
			os = CASE WHEN ? <> '' THEN ? ELSE os END,
			arch = CASE WHEN ? <> '' THEN ? ELSE arch END,
			hostname = CASE WHEN ? <> '' THEN ? ELSE hostname END,
			capabilities_json = CASE WHEN ? <> '' THEN ? ELSE capabilities_json END,
			last_seen_at = ?
		WHERE id = ? AND status = 'active'
	`, runtimeID, runtimeID, osName, osName, arch, arch, hostname, hostname,
		capabilities, capabilities, stamp(time.Now()), id)
	if err != nil {
		return false, fmt.Errorf("无法更新设备状态：%w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func scanDevice(row scanner) (model.Device, error) {
	var device model.Device
	var caps, lastSeen, revoked, created, reposRaw string
	var lastSeenNull, revokedNull sql.NullString
	if err := row.Scan(
		&device.ID, &device.Name, &device.Role, &device.Status, &device.RuntimeID,
		&device.OS, &device.Arch, &device.Hostname, &caps,
		&lastSeenNull, &revokedNull, &created, &reposRaw,
	); err != nil {
		return model.Device{}, err
	}
	device.Capabilities = parseCapabilities(caps)
	repos, err := decodeRepos(reposRaw)
	if err != nil {
		return model.Device{}, err
	}
	device.AllowedRepos = repos
	if lastSeenNull.Valid {
		lastSeen = lastSeenNull.String
		parsed, err := parseStamp(lastSeen)
		if err != nil {
			return model.Device{}, err
		}
		device.LastSeenAt = &parsed
	}
	if revokedNull.Valid {
		revoked = revokedNull.String
		parsed, err := parseStamp(revoked)
		if err != nil {
			return model.Device{}, err
		}
		device.RevokedAt = &parsed
	}
	parsed, err := parseStamp(created)
	if err != nil {
		return model.Device{}, err
	}
	device.CreatedAt = parsed
	return device, nil
}

func capabilitiesJSON(caps model.DeviceCapabilities) string {
	if caps.Agents == nil {
		caps.Agents = []model.AgentCapability{}
	}
	body, err := json.Marshal(caps)
	if err != nil || len(body) == 0 {
		return `{"agents":[]}`
	}
	return string(body)
}

func parseCapabilities(raw string) model.DeviceCapabilities {
	caps := model.DeviceCapabilities{Agents: []model.AgentCapability{}}
	if raw == "" {
		return caps
	}
	if err := json.Unmarshal([]byte(raw), &caps); err != nil || caps.Agents == nil {
		caps.Agents = []model.AgentCapability{}
	}
	return caps
}
