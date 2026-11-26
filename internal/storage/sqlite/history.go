package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/devices"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions"
)

const historyPageSize = 100

// AppendHistoryBatch atomically deduplicates messages, advances the durable
// cursor and appends one event. Repo identity is read from sessions and the
// Runner's RepoKey is deliberately ignored.
func (s *Store) AppendHistoryBatch(ctx context.Context, deviceID string, batch devices.Presence) (sessions.SyncBoundary, int64, error) {
	if deviceID == "" || batch.SessionKey == "" {
		return sessions.SyncBoundary{}, 0, errors.New("历史批次缺少设备或会话")
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return sessions.SyncBoundary{}, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fenceHistory(ctx, tx, deviceID, batch.SessionKey, batch.RunClaim); err != nil {
		return sessions.SyncBoundary{}, 0, err
	}
	var repoKey string
	if err := tx.QueryRowContext(ctx, `SELECT repo_key FROM sessions WHERE device_id=? AND session_key=?`, deviceID, batch.SessionKey).Scan(&repoKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sessions.SyncBoundary{}, 0, fmt.Errorf("会话尚未进入当前设备快照")
		}
		return sessions.SyncBoundary{}, 0, err
	}
	// A database created before repository binding was enforced may retain
	// rows under a different repo. Reset them before line-offset deduplication
	// so the new binding can upload its transcript normally.
	var stale int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM session_messages WHERE device_id=? AND session_key=? AND repo_key<>? LIMIT 1`, deviceID, batch.SessionKey, repoKey).Scan(&stale); err == nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_messages WHERE device_id=? AND session_key=?`, deviceID, batch.SessionKey); err != nil {
			return sessions.SyncBoundary{}, 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_sync_cursors WHERE device_id=? AND session_key=?`, deviceID, batch.SessionKey); err != nil {
			return sessions.SyncBoundary{}, 0, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return sessions.SyncBoundary{}, 0, err
	}
	var oldHead string
	var committed, synced int64
	err = tx.QueryRowContext(ctx, `SELECT file_head_hash, committed_offset, synced_records FROM session_sync_cursors WHERE device_id=? AND session_key=?`, deviceID, batch.SessionKey).Scan(&oldHead, &committed, &synced)
	if errors.Is(err, sql.ErrNoRows) {
		oldHead = batch.FileHeadHash
		committed, synced = 0, 0
		err = nil
	}
	if err != nil {
		return sessions.SyncBoundary{}, 0, err
	}
	reset := batch.Reset || (oldHead != "" && batch.FileHeadHash != "" && oldHead != batch.FileHeadHash) || batch.EndOffset < committed
	if reset {
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_messages WHERE device_id=? AND session_key=?`, deviceID, batch.SessionKey); err != nil {
			return sessions.SyncBoundary{}, 0, err
		}
		committed, synced = 0, 0
		oldHead = batch.FileHeadHash
	}
	inserted := 0
	for _, msg := range batch.Messages {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM session_messages WHERE device_id=? AND session_key=? AND line_offset=? AND msg_index=?`, deviceID, batch.SessionKey, msg.LineOffset, msg.MsgIndex).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return sessions.SyncBoundary{}, 0, err
		}
		var nextSeq int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(msg_seq),0)+1 FROM session_messages WHERE device_id=? AND session_key=?`, deviceID, batch.SessionKey).Scan(&nextSeq); err != nil {
			return sessions.SyncBoundary{}, 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_messages (device_id,session_key,repo_key,line_offset,line_end_offset,msg_index,msg_seq,role,kind,text,timestamp,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, deviceID, batch.SessionKey, repoKey, msg.LineOffset, msg.LineEndOffset, msg.MsgIndex, nextSeq, msg.Role, msg.Kind, msg.Text, msg.Timestamp, now()); err != nil {
			return sessions.SyncBoundary{}, 0, err
		}
		inserted++
	}
	advanced := batch.EndOffset > committed
	if advanced {
		committed = batch.EndOffset
	}
	if batch.SyncedRecords > synced {
		synced = batch.SyncedRecords
	}
	if batch.SyncedRecords == 0 && inserted > 0 {
		synced += int64(inserted)
	}
	if oldHead == "" {
		oldHead = batch.FileHeadHash
	}
	warnings, err := json.Marshal(batch.Warnings)
	if err != nil {
		return sessions.SyncBoundary{}, 0, fmt.Errorf("无法序列化历史同步告警：%w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_sync_cursors (device_id,session_key,file_head_hash,committed_offset,synced_records,warnings_json,synced_at) VALUES (?,?,?,?,?,?,?) ON CONFLICT(device_id,session_key) DO UPDATE SET file_head_hash=excluded.file_head_hash,committed_offset=excluded.committed_offset,synced_records=excluded.synced_records,warnings_json=excluded.warnings_json,synced_at=excluded.synced_at`, deviceID, batch.SessionKey, oldHead, committed, synced, string(warnings), now()); err != nil {
		return sessions.SyncBoundary{}, 0, err
	}
	seq := int64(0)
	if inserted > 0 || reset || advanced {
		res, err := tx.ExecContext(ctx, `INSERT INTO hub_events (event_type,device_id,session_key,repo_key,committed_offset,synced_records,created_at) VALUES ('history_appended',?,?,?,?,?,?)`, deviceID, batch.SessionKey, repoKey, committed, synced, now())
		if err != nil {
			return sessions.SyncBoundary{}, 0, err
		}
		seq, err = res.LastInsertId()
		if err != nil {
			return sessions.SyncBoundary{}, 0, fmt.Errorf("无法读取历史事件序号：%w", err)
		}
		// Bound the append-only replay window while retaining the newest
		// sequence numbers for Last-Event-ID clients. A trim failure means the
		// event table keeps growing without bound, so it is an error, not
		// ignorable housekeeping: the caller retries the idempotent batch.
		if _, err := tx.ExecContext(ctx, `DELETE FROM hub_events WHERE seq <= (SELECT COALESCE(MAX(seq),0)-10000 FROM hub_events)`); err != nil {
			return sessions.SyncBoundary{}, 0, fmt.Errorf("无法裁剪历史事件回放窗口：%w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return sessions.SyncBoundary{}, 0, err
	}
	return sessions.SyncBoundary{DeviceID: deviceID, CommittedOffset: committed, SyncedRecords: synced, SyncedAt: now()}, seq, nil
}

// ReadPersistedHistory returns messages newest-first, while Before is the
// oldest returned msg_seq for the next strictly older page.
func (s *Store) ReadPersistedHistory(ctx context.Context, deviceID, sessionKey string, before int64) (sessions.History, bool, error) {
	history := sessions.History{Messages: []sessions.Message{}, Warnings: []string{}, WarningDetails: []sessions.WarningDetail{}}
	var repoKey string
	if err := s.read.QueryRowContext(ctx, `SELECT repo_key FROM sessions WHERE device_id=? AND session_key=?`, deviceID, sessionKey).Scan(&repoKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return history, false, nil
		}
		return history, false, err
	}
	if state, ok, err := s.displayLineage(ctx, deviceID, sessionKey, repoKey); err != nil {
		return history, false, err
	} else if ok {
		h, err := s.readProtocolHistory(ctx, state, before)
		return h, true, err
	}
	var warningJSON string
	if err := s.read.QueryRowContext(ctx, `SELECT warnings_json FROM session_sync_cursors WHERE device_id=? AND session_key=?`, deviceID, sessionKey).Scan(&warningJSON); err == nil && warningJSON != "" {
		var details []sessions.WarningDetail
		if json.Unmarshal([]byte(warningJSON), &details) == nil {
			history.WarningDetails = details
			for _, detail := range details {
				history.Warnings = append(history.Warnings, detail.Message)
			}
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return history, true, err
	}
	query := `SELECT msg_seq,role,text,timestamp FROM session_messages WHERE device_id=? AND session_key=? AND repo_key=?`
	args := []any{deviceID, sessionKey, repoKey}
	if before > 0 {
		query += ` AND msg_seq < ?`
		args = append(args, before)
	}
	query += ` ORDER BY msg_seq DESC LIMIT ?`
	args = append(args, historyPageSize+1)
	rows, err := s.read.QueryContext(ctx, query, args...)
	if err != nil {
		return history, true, err
	}
	defer rows.Close()
	type row struct {
		seq     int64
		message sessions.Message
	}
	var values []row
	for rows.Next() {
		var v row
		if err := rows.Scan(&v.seq, &v.message.Role, &v.message.Text, &v.message.Time); err != nil {
			return history, true, err
		}
		values = append(values, v)
	}
	if err := rows.Err(); err != nil {
		return history, true, err
	}
	history.HasMore = len(values) > historyPageSize
	if history.HasMore {
		values = values[:historyPageSize]
	}
	for i := len(values) - 1; i >= 0; i-- {
		history.Messages = append(history.Messages, values[i].message)
	}
	if len(values) > 0 {
		history.Before = values[len(values)-1].seq
	}
	return history, true, nil
}

// SyncBoundary reads the last durable cursor and current device presence.
func (s *Store) SyncBoundary(ctx context.Context, deviceID, sessionKey string, online bool) (sessions.SyncBoundary, error) {
	b := sessions.SyncBoundary{DeviceID: deviceID, DeviceOnline: online}
	var name string
	// A missing device row is a legitimate empty display name (for example a
	// device removed from this pairing generation). Anything else is a storage
	// failure that must not be reported as "unknown device".
	if err := s.read.QueryRowContext(ctx, `SELECT name FROM devices WHERE id=?`, deviceID).Scan(&name); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return b, err
	}
	b.DeviceName = name
	var repo string
	if err := s.read.QueryRowContext(ctx, `SELECT repo_key FROM sessions WHERE device_id=? AND session_key=?`, deviceID, sessionKey).Scan(&repo); err == nil {
		if state, ok, err := s.displayLineage(ctx, deviceID, sessionKey, repo); err != nil {
			return b, err
		} else if ok {
			b.CommittedOffset, b.SyncedRecords = state.HistoryHead.Offset, state.HistoryHead.Records
			return b, nil
		}
	}
	var offset, records int64
	var at string
	err := s.read.QueryRowContext(ctx, `SELECT committed_offset,synced_records,synced_at FROM session_sync_cursors WHERE device_id=? AND session_key=?`, deviceID, sessionKey).Scan(&offset, &records, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	b.CommittedOffset, b.SyncedRecords, b.SyncedAt = offset, records, at
	return b, nil
}

// SyncCursors returns durable per-session cursors for hello_ack resume.
func (s *Store) SyncCursors(ctx context.Context, deviceID string) (map[string]sessions.HistoryCursor, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT session_key, file_head_hash, committed_offset, synced_records FROM session_sync_cursors WHERE device_id=?`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]sessions.HistoryCursor{}
	for rows.Next() {
		var key string
		var cursor sessions.HistoryCursor
		if err := rows.Scan(&key, &cursor.FileHeadHash, &cursor.Offset, &cursor.SyncedRecords); err != nil {
			return nil, err
		}
		out[key] = cursor
	}
	return out, rows.Err()
}

// ListEventsAfter returns events in sequence order. Authorization is applied
// by the Hub service after mapping each event to the current session row.
func (s *Store) ListEventsAfter(ctx context.Context, seq int64) ([]sessions.HubEvent, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT seq,event_type,device_id,session_key,repo_key,committed_offset,synced_records,created_at FROM hub_events WHERE seq>? ORDER BY seq ASC`, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sessions.HubEvent{}
	for rows.Next() {
		var e sessions.HubEvent
		if err := rows.Scan(&e.Seq, &e.EventType, &e.DeviceID, &e.SessionKey, &e.RepoKey, &e.CommittedOffset, &e.SyncedRecords, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ResetDeviceSync removes history and cursors from an old pairing generation.
func (s *Store) ResetDeviceSync(ctx context.Context, deviceID string) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{"session_messages", "session_sync_cursors", "hub_events"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE device_id=?", deviceID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// BackupReport is emitted by backup/restore verification.
type BackupReport struct {
	UnavailableObjects []string `json:"unavailableObjects,omitempty"`
	Database           string   `json:"database"`
	Repositories       int      `json:"repositories"`
	Sessions           int      `json:"sessions"`
	Messages           int      `json:"messages"`
	MaxCommittedOffset int64    `json:"maxCommittedOffset"`
	Integrity          string   `json:"integrityCheck"`
	ForeignKeys        string   `json:"foreignKeyCheck"`
}

// BackupTo creates an online consistent SQLite snapshot using VACUUM INTO.
// The snapshot is written to a private temporary file beside the destination
// and replaces out only after it passes integrity and foreign-key verification.
// A failure, cancellation or bad destination leaves any previous backup intact.
func (s *Store) BackupTo(ctx context.Context, out string) error {
	if strings.TrimSpace(out) == "" {
		return errors.New("缺少备份路径")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.write == nil {
		return errors.New("无法备份已关闭的 SQLite 数据库")
	}

	outPath, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	outPath = filepath.Clean(outPath)
	srcPath, err := filepath.Abs(s.path)
	if err != nil {
		return err
	}
	srcPath = filepath.Clean(srcPath)
	if strings.EqualFold(outPath, srcPath) {
		return errors.New("备份路径不能覆盖当前数据库")
	}
	if info, statErr := os.Lstat(outPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("备份路径必须是普通文件")
		}
		if sourceInfo, sourceErr := os.Stat(srcPath); sourceErr == nil && os.SameFile(info, sourceInfo) {
			return errors.New("备份路径不能覆盖当前数据库")
		}
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("无法检查备份路径：%w", statErr)
	}

	dir := filepath.Dir(outPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".agentrepo-backup-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	owned := true
	defer func() {
		_ = tmp.Close()
		if owned {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Close(); err != nil {
		return err
	}

	// SQLite accepts an existing empty VACUUM INTO target and rewrites it, so
	// the CreateTemp file can be used as-is. The real database is never the
	// target: outPath is checked above, and the temporary name is unique.
	quoted := "'" + strings.ReplaceAll(filepath.Clean(tmpPath), "'", "''") + "'"
	if _, err := s.write.ExecContext(ctx, "VACUUM INTO "+quoted); err != nil {
		return fmt.Errorf("无法生成 SQLite 备份：%w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("无法设置 SQLite 备份权限：%w", err)
	}

	report, err := VerifyBackup(ctx, tmpPath)
	if err != nil {
		return fmt.Errorf("无法校验 SQLite 备份：%w", err)
	}
	if report.Integrity != "ok" || report.ForeignKeys != "ok" {
		return fmt.Errorf("备份完整性校验失败：integrity=%s foreign_keys=%s", report.Integrity, report.ForeignKeys)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Flush the verified snapshot. VerifyBackup has closed its handles, so the
	// temp file can be renamed on Windows without a sharing violation.
	check, err := os.OpenFile(tmpPath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("无法打开 SQLite 备份：%w", err)
	}
	if err := check.Sync(); err != nil {
		_ = check.Close()
		return fmt.Errorf("无法刷新 SQLite 备份：%w", err)
	}
	if err := check.Close(); err != nil {
		return fmt.Errorf("无法关闭 SQLite 备份：%w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := atomicfile.Replace(tmpPath, outPath); err != nil {
		return fmt.Errorf("无法替换 SQLite 备份：%w", err)
	}
	owned = false
	return nil
}

func verifyDB(ctx context.Context, path string) (BackupReport, error) {
	dsn, err := fileDSN(path, readerQuery())
	if err != nil {
		return BackupReport{}, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return BackupReport{}, err
	}
	defer db.Close()
	if err := validateSchema(ctx, db); err != nil {
		return BackupReport{}, err
	}
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		return BackupReport{}, err
	}
	var fk string
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return BackupReport{}, err
	}
	defer rows.Close()
	fk = "ok"
	if rows.Next() {
		fk = "failed"
	}
	if err := rows.Err(); err != nil {
		return BackupReport{}, err
	}
	if err := validateMigrations(ctx, db); err != nil {
		return BackupReport{}, err
	}
	var repos, sessions, messages int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT repo_key) FROM sessions WHERE repo_key<>''").Scan(&repos); err != nil {
		return BackupReport{}, err
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions").Scan(&sessions); err != nil {
		return BackupReport{}, err
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM session_messages").Scan(&messages); err != nil {
		return BackupReport{}, err
	}
	var maxOffset sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT MAX(committed_offset) FROM session_sync_cursors").Scan(&maxOffset); err != nil {
		return BackupReport{}, err
	}
	return BackupReport{Database: path, Repositories: repos, Sessions: sessions, Messages: messages, MaxCommittedOffset: maxOffset.Int64, Integrity: integrity, ForeignKeys: fk}, nil
}

// requiredBackupTables is every table the latest embedded migration history
// creates, including tables the migration runner itself creates
// (schema_migrations). Transient tables that a migration drops or renames in
// place (for example blob_refs_with_repo_key or the legacy execution tables)
// are intentionally absent. TestRequiredBackupTablesMatchLatestMigrations
// compares this list with a freshly migrated database, so a new migration that
// creates a table fails that test until the table is added here.
var requiredBackupTables = []string{
	"devices", "sessions", "annotations", "scan_roots", "legacy_metadata_imports",
	"pairing_tokens", "auth_sessions", "blob_objects", "blob_refs", "blob_uploads",
	"blob_parts", "device_workspaces", "device_snapshots", "session_sync_cursors",
	"session_messages", "hub_events", "schema_migrations",
	"protocol_runtimes", "protocol_lineages", "protocol_copies", "protocol_receipts",
	"protocol_history", "protocol_object_pins", "protocol_listening",
	"protocol_live_heads", "protocol_live_batches", "protocol_live_items", "protocol_live_pins",
	"protocol_live_status", "protocol_runtime_replacements", "checkpoint_gc_queue",
	"protocol_entity_ids", "execution_operation_journal", "project_workspace_catalog",
	"protocol_recovery_trust_keys", "protocol_recovery_profiles", "protocol_recovery_challenges",
	"protocol_recovery_acceptances", "protocol_recovery_revocations", "protocol_recovery_pins",
	"handoffs", "handoff_events", "handoff_event_actions",
	"execution_approvals",
}

func validateSchema(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return fmt.Errorf("无法读取 SQLite 表结构：%w", err)
	}
	defer rows.Close()
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("无法读取 SQLite 表结构：%w", err)
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("无法读取 SQLite 表结构：%w", err)
	}
	required, err := requiredTablesForHistory(ctx, db)
	if err != nil {
		return err
	}
	missing := make([]string, 0)
	for _, name := range required {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("备份缺少必需表：%s", strings.Join(missing, ", "))
	}
	return nil
}

func validateMigrations(ctx context.Context, db *sql.DB) error {
	migrations, err := EmbeddedMigrations()
	if err != nil {
		return err
	}
	known := make(map[int]Migration, len(migrations))
	for _, migration := range migrations {
		known[migration.Version] = migration
	}
	if len(migrations) == 0 {
		return errors.New("程序未嵌入任何数据库迁移")
	}
	rows, err := db.QueryContext(ctx, `SELECT version, name, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return fmt.Errorf("无法读取备份迁移记录：%w", err)
	}
	defer rows.Close()
	seen := map[int]bool{}
	maxApplied := 0
	latest := migrations[len(migrations)-1].Version
	legacyGC := false
	for rows.Next() {
		var version int
		var name, checksum string
		if err := rows.Scan(&version, &name, &checksum); err != nil {
			return fmt.Errorf("无法读取备份迁移记录：%w", err)
		}
		migration, ok := known[version]
		if !ok || version > latest {
			return fmt.Errorf("备份迁移版本 %d 超出当前程序支持范围", version)
		}
		if version == 12 && name == "0012_checkpoint_gc.sql" && checksum == known[16].Checksum {
			legacyGC = true
		} else if name != migration.Name || checksum != migration.Checksum {
			return fmt.Errorf("备份迁移 %d 校验和或名称不匹配", version)
		}
		if seen[version] {
			return fmt.Errorf("备份迁移版本重复：%d", version)
		}
		seen[version] = true
		if version > maxApplied {
			maxApplied = version
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("无法读取备份迁移记录：%w", err)
	}
	if legacyGC {
		if maxApplied != 12 {
			return errors.New("旧版工作区迁移记录不一致")
		}
		latest = 12
	} else if maxApplied >= 15 && maxApplied <= 17 {
		// Main published these schemas before the PR72 recovery migrations.
		// Each row above has already matched its exact name and checksum.
		latest = maxApplied
	}
	if maxApplied != latest {
		return fmt.Errorf("备份迁移版本不完整：当前 %d，要求 %d", maxApplied, latest)
	}
	for version := 1; version <= latest; version++ {
		if !seen[version] {
			return fmt.Errorf("备份迁移版本不连续，缺少 %d", version)
		}
	}
	return nil
}

// RestoreAndVerify atomically installs a backup into dataDir after checking it.
func RestoreAndVerify(ctx context.Context, backup, dataDir string) (BackupReport, error) {
	if _, err := os.Stat(backup); err != nil {
		return BackupReport{}, err
	}
	report, err := verifyDB(ctx, backup)
	if err != nil {
		return BackupReport{}, err
	}
	if report.Integrity != "ok" || report.ForeignKeys != "ok" {
		return report, errors.New("备份完整性校验失败")
	}
	target := filepath.Join(dataDir, "hub", "agentrepo.db")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return BackupReport{}, err
	}
	tmp := target + ".restore.tmp"
	_ = os.Remove(tmp)
	if err := copyFile(backup, tmp); err != nil {
		return BackupReport{}, err
	}
	// Verify the copied file before moving it into place. This closes the gap
	// between validating the source and installing a truncated or concurrently
	// changed copy.
	tmpReport, err := verifyDB(ctx, tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return BackupReport{}, err
	}
	if tmpReport.Integrity != "ok" || tmpReport.ForeignKeys != "ok" {
		_ = os.Remove(tmp)
		return tmpReport, errors.New("备份完整性校验失败")
	}
	_ = os.Remove(target + "-wal")
	_ = os.Remove(target + "-shm")
	old := target + ".restore.old"
	_ = os.Remove(old)
	hadTarget := false
	if _, err := os.Stat(target); err == nil {
		if err := os.Rename(target, old); err != nil {
			_ = os.Remove(tmp)
			return BackupReport{}, err
		}
		hadTarget = true
	}
	if err := os.Rename(tmp, target); err != nil {
		if hadTarget {
			_ = os.Rename(old, target)
		}
		return BackupReport{}, err
	}
	_ = os.Chmod(target, 0o600)
	finalReport, finalErr := verifyDB(ctx, target)
	if finalErr != nil || finalReport.Integrity != "ok" || finalReport.ForeignKeys != "ok" {
		_ = os.Remove(target)
		if hadTarget {
			_ = os.Rename(old, target)
		}
		if finalErr != nil {
			return finalReport, finalErr
		}
		return finalReport, errors.New("恢复后的数据库完整性校验失败")
	}
	_ = os.Remove(old)
	return finalReport, nil
}

// VerifyBackup checks a standalone backup without changing any data directory.
func VerifyBackup(ctx context.Context, backup string) (BackupReport, error) {
	return verifyDB(ctx, backup)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
