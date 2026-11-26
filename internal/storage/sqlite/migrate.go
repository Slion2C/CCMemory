package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Migration is one embedded, forward-only schema change.
type Migration struct {
	Version  int
	Name     string
	Checksum string
	SQL      string
}

// EmbeddedMigrations returns the migrations compiled into the binary, in
// version order. Checksums are SHA-256 of the file bytes.
func EmbeddedMigrations() ([]Migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("无法读取内嵌迁移：%w", err)
	}
	out := make([]Migration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		body, err := migrationFS.ReadFile(path.Join("migrations", entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("无法读取迁移 %s：%w", entry.Name(), err)
		}
		m, err := parseMigration(entry.Name(), body)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	for i, m := range out {
		if m.Version != i+1 {
			return nil, fmt.Errorf("内嵌迁移版本不连续：期望 %d，实际 %d（%s）", i+1, m.Version, m.Name)
		}
	}
	return out, nil
}

func parseMigration(name string, body []byte) (Migration, error) {
	stem := strings.TrimSuffix(name, ".sql")
	prefix, _, ok := strings.Cut(stem, "_")
	if !ok {
		return Migration{}, fmt.Errorf("迁移文件名需要 NNNN_name.sql 形式：%s", name)
	}
	version, err := strconv.Atoi(prefix)
	if err != nil || version < 1 {
		return Migration{}, fmt.Errorf("迁移版本无效：%s", name)
	}
	sum := sha256.Sum256(body)
	return Migration{
		Version:  version,
		Name:     name,
		Checksum: hex.EncodeToString(sum[:]),
		SQL:      string(body),
	}, nil
}

func (s *Store) migrate(ctx context.Context) error {
	migrations, err := EmbeddedMigrations()
	if err != nil {
		return err
	}
	if _, err := s.write.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			checksum TEXT NOT NULL,
			applied_at TEXT NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("无法初始化迁移记录表：%w", err)
	}

	applied, err := s.appliedMigrations(ctx)
	if err != nil {
		return err
	}
	maxEmbedded := 0
	byVersion := make(map[int]Migration, len(migrations))
	for _, m := range migrations {
		byVersion[m.Version] = m
		if m.Version > maxEmbedded {
			maxEmbedded = m.Version
		}
	}
	maxApplied := 0
	for version := range applied {
		if version > maxApplied {
			maxApplied = version
		}
	}
	// PR #59 shipped the GC table as v12 before main assigned v12 to live sync.
	// Its DDL is idempotent. Replay main's v12 in place, then record GC as v16.
	legacyGC := maxApplied == 12 && applied[12] == byVersion[16].Checksum
	for version := 1; version <= maxApplied; version++ {
		checksum, ok := applied[version]
		if !ok {
			return fmt.Errorf("数据库迁移版本不连续，缺少 %d", version)
		}
		m, ok := byVersion[version]
		if !ok {
			return fmt.Errorf("数据库版本 %d 高于本程序支持的 %d，拒绝降级", version, maxEmbedded)
		}
		if legacyGC && version == 12 {
			continue
		}
		if checksum != m.Checksum {
			return fmt.Errorf("迁移 %d（%s）校验和不匹配：数据库记录 %s，程序内嵌 %s", version, m.Name, checksum, m.Checksum)
		}
	}

	for _, m := range migrations {
		if _, done := applied[m.Version]; done && !(legacyGC && m.Version == 12) {
			continue
		}
		if err := s.applyOne(ctx, m, legacyGC && m.Version == 12); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) appliedMigrations(ctx context.Context) (map[int]string, error) {
	rows, err := s.write.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("无法读取迁移记录：%w", err)
	}
	defer rows.Close()
	out := map[int]string{}
	for rows.Next() {
		var version int
		var checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return nil, err
		}
		out[version] = checksum
	}
	return out, rows.Err()
}

func (s *Store) applyOne(ctx context.Context, m Migration, replaceGC bool) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if replaceGC {
		if _, err := tx.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version=12 AND name='0012_checkpoint_gc.sql'"); err != nil {
			return err
		}
	}
	for _, stmt := range splitSQL(m.SQL) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行迁移 %s 失败：%w", m.Name, err)
		}
	}
	if m.Version == 10 {
		if err := migrateExecutionEntities(ctx, tx); err != nil {
			return fmt.Errorf("迁移执行实体失败：%w", err)
		}
	}
	if m.Version == 30 {
		if err := migrateReceiptRetention(ctx, tx); err != nil {
			return fmt.Errorf("迁移回执保留列失败：%w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO schema_migrations (version, name, checksum, applied_at)
		VALUES (?, ?, ?, ?)
	`, m.Version, m.Name, m.Checksum, now()); err != nil {
		return fmt.Errorf("记录迁移 %s 失败：%w", m.Name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移 %s 失败：%w", m.Name, err)
	}
	return nil
}

// splitSQL breaks a migration file into statements. Line comments are removed
// first so a semicolon inside a comment is not a separator. Embedded migrations
// do not contain semicolons inside string literals; the driver prepares one
// statement at a time.
func splitSQL(sqlText string) []string {
	var cleaned strings.Builder
	for _, line := range strings.Split(sqlText, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		cleaned.WriteString(line)
		cleaned.WriteByte('\n')
	}
	parts := strings.Split(cleaned.String(), ";")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		stmt := strings.TrimSpace(part)
		if stmt == "" {
			continue
		}
		out = append(out, stmt)
	}
	return out
}

// migrateReceiptRetention adds the created_at column and its prune index to
// protocol_receipts. It is an additive, idempotent step: older builds and legacy
// test fixtures that already carry the column replay this version unchanged.
func migrateReceiptRetention(ctx context.Context, tx *sql.Tx) error {
	var columns int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('protocol_receipts') WHERE name='created_at'`).Scan(&columns); err != nil {
		return err
	}
	if columns == 0 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE protocol_receipts ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// Existing rows are admitted for one full retention window from the upgrade
	// instead of being dropped on the first compact.
	if _, err := tx.ExecContext(ctx, `UPDATE protocol_receipts SET created_at=? WHERE created_at=''`, now()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS protocol_receipts_operation_created ON protocol_receipts(operation, created_at)`)
	return err
}

// migrationCount is used by tests to assert a re-open does not re-apply.
func (s *Store) migrationCount(ctx context.Context) (int, error) {
	var n int
	err := s.write.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n)
	return n, err
}
