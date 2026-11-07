package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/platform/datalock"
)

// The PR #72 release candidate recorded its recovery and upload-retention migrations as 0016 and
// 0017. Main now owns 0016 (checkpoint GC) and 0017 (project workspaces), so the PR files moved to
// 0018 and 0019 with their SQL bytes unchanged. MigratePR72 rewrites an rc history into the merged
// history. It runs offline, under the data-dir lock, and never through the normal startup migration.
const (
	pr72RecoveryName  = "0016_recovery_evidence.sql"
	pr72RetentionName = "0017_upload_retention.sql"
)

// pr72Fault is a test hook. When it returns an error, the migration transaction fails before the
// named version is applied, which must roll back every change.
var pr72Fault func(version int) error

// pr72BeforeMkdir is a test hook. It runs after a backup path component passed its check and before
// the component is created, so a test can replace an ancestor in that window.
var pr72BeforeMkdir func(dir string)

// MigrationReport describes the outcome of MigratePR72.
type MigrationReport struct {
	// Changed is false when the history already matched the merged build and nothing was written.
	Changed bool
	// Shape is the source history: "pr72-rc-16" or "pr72-rc-16-17". "merged" and "main-17" mean the
	// database has no PR #72 rows and nothing was rewritten.
	Shape string
	// Backup is the directory holding the verified copy of the database and the content store.
	Backup string
}

type schemaRow struct {
	version  int
	name     string
	checksum string
}

// MigratePR72 converts a PR #72 release-candidate database into the merged history. The steps are
// fixed: take the data-dir lock, read and validate every recorded migration, check the expected
// schema, back up and verify the database and content store, then rewrite and apply everything in
// one transaction. Unknown or mixed history fails closed before any write. backupPath must not exist.
func MigratePR72(ctx context.Context, dataDir, backupPath string) (MigrationReport, error) {
	var rep MigrationReport
	if dataDir == "" || backupPath == "" {
		return rep, errors.New("需要 --data-dir 和 --backup")
	}
	lock, err := datalock.Acquire(dataDir)
	if err != nil {
		return rep, err
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()

	if err := validateBackupPath(dataDir, backupPath); err != nil {
		return rep, err
	}
	dbPath := filepath.Join(dataDir, "hub", "agentrepo.db")
	if err := requireRegularFile(dbPath); err != nil {
		return rep, fmt.Errorf("数据库不可用：%w", err)
	}
	objects := filepath.Join(dataDir, "hub", "objects")
	if err := requireDirOrAbsent(objects); err != nil {
		return rep, fmt.Errorf("内容存储不可用：%w", err)
	}
	db, err := openRawWriter(dbPath)
	if err != nil {
		return rep, err
	}
	defer db.Close()

	rows, err := readSchemaRows(ctx, db)
	if err != nil {
		return rep, err
	}
	shape, err := classifyPR72(rows)
	if err != nil {
		return rep, err
	}
	rep.Shape = shape
	if shape == "merged" || shape == "main-17" {
		return rep, nil
	}
	if err := checkPR72Schema(ctx, db, shape); err != nil {
		return rep, err
	}
	if err := verifyClosurePR72(ctx, db, objects); err != nil {
		return rep, fmt.Errorf("源数据库或内容存储不完整，未备份也未修改：%w", err)
	}

	if err := backupPR72(ctx, db, dataDir, backupPath); err != nil {
		return rep, fmt.Errorf("备份失败，未修改数据库：%w", err)
	}
	rep.Backup = backupPath

	if err := applyPR72(ctx, db, shape); err != nil {
		return rep, fmt.Errorf("迁移失败，事务已回滚；备份保留在 %s：%w", backupPath, err)
	}
	rep.Changed = true
	return rep, nil
}

func openRawWriter(path string) (*sql.DB, error) {
	// Opening an offline candidate must not change its persistent journal mode
	// before its history and schema have been recognized and backed up.
	query := writerQuery()
	pragmas := query["_pragma"][:0]
	for _, pragma := range query["_pragma"] {
		if !strings.HasPrefix(pragma, "journal_mode(") {
			pragmas = append(pragmas, pragma)
		}
	}
	query["_pragma"] = pragmas
	query.Set("mode", "rw") // Refuse to create a database if the candidate disappeared.
	dsn, err := fileDSN(path, query)
	if err != nil {
		return nil, err
	}
	db, err := openPool(dsn, 1)
	if err != nil {
		return nil, fmt.Errorf("无法打开 SQLite：%w", err)
	}
	return db, nil
}

// rowQuerier is satisfied by *sql.DB and *sql.Tx, so one reader checks the database before the
// backup and inside the migration transaction.
type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func readSchemaRows(ctx context.Context, db rowQuerier) (map[int]schemaRow, error) {
	rs, err := db.QueryContext(ctx, `SELECT version, name, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("无法读取迁移记录：%w", err)
	}
	defer rs.Close()
	out := map[int]schemaRow{}
	for rs.Next() {
		var r schemaRow
		if err := rs.Scan(&r.version, &r.name, &r.checksum); err != nil {
			return nil, err
		}
		out[r.version] = r
	}
	return out, rs.Err()
}

// classifyPR72 checks that the recorded history is exactly one of the known shapes. Each row must
// match its name and checksum, and versions must be contiguous from 1.
func classifyPR72(rows map[int]schemaRow) (string, error) {
	main, err := EmbeddedMigrations()
	if err != nil {
		return "", err
	}
	byVersion := map[int]Migration{}
	for _, m := range main {
		byVersion[m.Version] = m
	}
	if len(rows) == 0 {
		return "", errors.New("数据库没有迁移记录，不是 PR #72 候选库")
	}
	for v := 1; v <= len(rows); v++ {
		if _, ok := rows[v]; !ok {
			return "", fmt.Errorf("迁移记录不连续，缺少版本 %d，拒绝迁移", v)
		}
	}
	if len(rows) != maxVersionOf(rows) {
		return "", errors.New("迁移记录包含未知版本，拒绝迁移")
	}
	if len(rows) == len(main) {
		merged := true
		for _, m := range main {
			if r := rows[m.Version]; r.name != m.Name || r.checksum != m.Checksum {
				merged = false
				break
			}
		}
		if merged {
			return "merged", nil
		}
	}
	for v := 1; v <= 15; v++ {
		r := rows[v]
		if m := byVersion[v]; r.name != m.Name || r.checksum != m.Checksum {
			return "", fmt.Errorf("版本 %d（%s）不是已知历史，拒绝迁移", v, r.name)
		}
	}
	r16, has16 := rows[16]
	if !has16 {
		return "", errors.New("PR #72 候选库的迁移记录不完整，拒绝迁移")
	}
	recovery := byVersion[18]
	retention := byVersion[19]
	mainGC, mainPW := byVersion[16], byVersion[17]
	switch {
	case r16.name == pr72RecoveryName && r16.checksum == recovery.Checksum:
		r17, has17 := rows[17]
		if !has17 {
			if len(rows) != 16 {
				return "", errors.New("版本 16 之后存在未知记录，拒绝迁移")
			}
			return "pr72-rc-16", nil
		}
		if r17.name != pr72RetentionName || r17.checksum != retention.Checksum || len(rows) != 17 {
			return "", errors.New("版本 17 不是 PR #72 的 upload_retention，拒绝迁移")
		}
		return "pr72-rc-16-17", nil
	case r16.name == mainGC.Name && r16.checksum == mainGC.Checksum:
		if len(rows) == 17 {
			r17 := rows[17]
			if r17.name == mainPW.Name && r17.checksum == mainPW.Checksum {
				return "main-17", nil
			}
		}
		return "", errors.New("历史不是 PR #72 候选库，也不是完整的合并历史，拒绝迁移")
	default:
		return "", fmt.Errorf("版本 16（%s）校验和未知，拒绝迁移", r16.name)
	}
}

func maxVersionOf(rows map[int]schemaRow) int {
	max := 0
	for v := range rows {
		if v > max {
			max = v
		}
	}
	return max
}

// checkPR72Schema verifies the objects the rc history must have, and the objects it must not have.
func checkPR72Schema(ctx context.Context, db *sql.DB, shape string) error {
	present, err := schemaObjects(ctx, db)
	if err != nil {
		return err
	}
	if !present["table:protocol_recovery_trust_keys"] {
		return errors.New("预期表 protocol_recovery_trust_keys 缺失，拒绝迁移")
	}
	hasIndex := present["index:blob_uploads_owner_expiry_idx"]
	if shape == "pr72-rc-16-17" && !hasIndex {
		return errors.New("版本 17 的索引缺失，拒绝迁移")
	}
	if shape == "pr72-rc-16" && hasIndex {
		return errors.New("版本 16 库已有版本 17 的索引，历史与结构不一致，拒绝迁移")
	}
	for _, forbidden := range []string{"table:checkpoint_gc_queue", "table:project_workspace_catalog"} {
		if present[forbidden] {
			return fmt.Errorf("PR #72 候选库不应包含 %s，拒绝迁移", strings.TrimPrefix(forbidden, "table:"))
		}
	}
	return checkKnownPR72DDL(ctx, db, shape)
}

// Compare the actual SQLite DDL with a fresh known RC schema, including columns,
// constraints, indexes, views and triggers. Names alone cannot prove that a
// migration whose row survived has actually retained its original structure.
func checkKnownPR72DDL(ctx context.Context, db *sql.DB, shape string) error {
	expected, err := openPool(":memory:", 1)
	if err != nil {
		return err
	}
	defer expected.Close()
	if _, err := expected.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		checksum TEXT NOT NULL,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return err
	}
	ms, err := EmbeddedMigrations()
	if err != nil {
		return err
	}
	store := &Store{write: expected}
	for _, m := range ms {
		if m.Version <= 15 || m.Version == 18 || (m.Version == 19 && shape == "pr72-rc-16-17") {
			if err := store.applyOne(ctx, m, false); err != nil {
				return fmt.Errorf("无法构造已知 PR #72 结构：%w", err)
			}
		}
	}
	read := func(db *sql.DB) (map[string]string, error) {
		rows, err := db.QueryContext(ctx, `SELECT type, name, sql FROM sqlite_master WHERE substr(name, 1, 7) <> 'sqlite_' AND sql IS NOT NULL`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var typ, name, ddl string
			if err := rows.Scan(&typ, &name, &ddl); err != nil {
				return nil, err
			}
			out[typ+":"+name] = normalizeSchemaSQL(ddl)
		}
		return out, rows.Err()
	}
	want, err := read(expected)
	if err != nil {
		return err
	}
	got, err := read(db)
	if err != nil {
		return err
	}
	if len(got) != len(want) {
		return errors.New("数据库结构与已知 PR #72 候选库不一致，拒绝迁移")
	}
	for name, ddl := range want {
		if got[name] != ddl {
			return fmt.Errorf("%s 的结构与已知 PR #72 候选库不一致，拒绝迁移", name)
		}
	}
	return nil
}

// SQLite's whitespace is ASCII. Unicode spaces can be identifier characters,
// and whitespace inside quoted literals/identifiers or comments is significant.
func normalizeSchemaSQL(sql string) string {
	var out strings.Builder
	space := false
	for i := 0; i < len(sql); {
		c := sql[i]
		if c == ' ' || c >= '\t' && c <= '\r' {
			space = out.Len() > 0
			i++
			continue
		}
		if space {
			out.WriteByte(' ')
			space = false
		}
		start := i
		switch {
		case c == '\'' || c == '"' || c == '`' || c == '[':
			end := c
			if c == '[' {
				end = ']'
			}
			i++
			for i < len(sql) {
				if sql[i] == end {
					i++
					if end != ']' && i < len(sql) && sql[i] == end {
						i++ // SQL escapes a quote by doubling it.
						continue
					}
					break
				}
				i++
			}
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			i += 2
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			if i < len(sql) {
				i++ // Preserve the line-comment terminator.
			}
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			i += 2
			for i < len(sql) {
				if sql[i] == '*' && i+1 < len(sql) && sql[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
		default:
			i++
		}
		out.WriteString(sql[start:i])
	}
	return out.String()
}

func schemaObjects(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rs, err := db.QueryContext(ctx, `SELECT type, name FROM sqlite_master WHERE type IN ('table','index')`)
	if err != nil {
		return nil, fmt.Errorf("无法读取表结构：%w", err)
	}
	defer rs.Close()
	out := map[string]bool{}
	for rs.Next() {
		var typ, name string
		if err := rs.Scan(&typ, &name); err != nil {
			return nil, err
		}
		out[typ+":"+name] = true
	}
	return out, rs.Err()
}

// backupPR72 writes a consistent copy of the database and the content store, then verifies both
// by reopening the copy and comparing every content file's SHA-256 with its source.
func backupPR72(ctx context.Context, db *sql.DB, dataDir, backupPath string) error {
	if _, err := os.Stat(backupPath); err == nil {
		return fmt.Errorf("备份路径已存在：%s", backupPath)
	}
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	absBackup, err := filepath.Abs(backupPath)
	if err != nil {
		return err
	}
	protected := protectedTrees(absData)
	if err := createBackupDir(absBackup, protected); err != nil {
		return err
	}
	// The directory was checked when it was created. Check it again before any write, because a
	// path component may have been replaced in the meantime.
	if err := checkNoOverlap(absBackup, protected, backupPath); err != nil {
		return err
	}
	dbCopy := filepath.Join(absBackup, "agentrepo.db")
	quoted := strings.ReplaceAll(dbCopy, "'", "''")
	if _, err := db.ExecContext(ctx, "VACUUM INTO '"+quoted+"'"); err != nil {
		return fmt.Errorf("无法复制数据库：%w", err)
	}
	if err := syncFile(dbCopy); err != nil {
		return err
	}
	src := filepath.Join(dataDir, "hub", "objects")
	dst := filepath.Join(absBackup, "objects")
	if err := copyTreePR72(src, dst); err != nil {
		return fmt.Errorf("无法复制内容存储：%w", err)
	}
	if err := verifyBackupPR72(ctx, dbCopy, db, src, dst); err != nil {
		return err
	}
	return nil
}

// validateBackupPath refuses a backup location that is the data directory, inside it, or contains
// it, or that reaches the data directory or content store through a link. A backup inside those
// trees could overwrite, or be overwritten by, the source database and content store.
func validateBackupPath(dataDir, backupPath string) error {
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	absBackup, err := filepath.Abs(backupPath)
	if err != nil {
		return err
	}
	if pathWithin(absBackup, absData) || pathWithin(absData, absBackup) {
		return fmt.Errorf("备份路径与数据目录重叠，拒绝：%s", backupPath)
	}
	if _, err := os.Lstat(absBackup); err == nil {
		return fmt.Errorf("备份路径已存在：%s", backupPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("无法检查备份路径：%w", err)
	}
	return checkNoOverlap(absBackup, protectedTrees(absData), backupPath)
}

// protectedTrees lists the data directory and its content store. Both are compared against any
// backup location.
func protectedTrees(absData string) []string {
	return []string{absData, filepath.Join(absData, "hub", "objects")}
}

// checkNoOverlap fails when path names, or lies inside or contains, any protected tree.
func checkNoOverlap(path string, protected []string, shown string) error {
	for _, p := range protected {
		hit, err := aliasOverlap(path, p)
		if err != nil {
			return fmt.Errorf("无法解析备份路径 %s：%w", shown, err)
		}
		if hit {
			return fmt.Errorf("备份路径与数据目录或内容存储重叠（含符号链接或连接点别名），拒绝：%s", shown)
		}
	}
	return nil
}

// aliasOverlap reports whether a and b name the same location or one lies inside the other. It
// compares lexical paths, resolved real paths, and the file identity of existing ancestors.
func aliasOverlap(a, b string) (bool, error) {
	ra, err := resolveReal(a)
	if err != nil {
		return false, err
	}
	rb, err := resolveReal(b)
	if err != nil {
		return false, err
	}
	if pathWithin(ra, rb) || pathWithin(rb, ra) || pathWithin(a, b) || pathWithin(b, a) {
		return true, nil
	}
	return identityWithin(a, b) || identityWithin(b, a), nil
}

// identityWithin reports whether child, or an existing ancestor of child, is the same file as
// parent. Stat follows links, so an alias made by a symbolic link or junction matches by identity.
func identityWithin(child, parent string) bool {
	pi, err := os.Stat(parent)
	if err != nil {
		return false
	}
	p := filepath.Clean(child)
	for {
		if ci, err := os.Stat(p); err == nil && os.SameFile(ci, pi) {
			return true
		}
		next := filepath.Dir(p)
		if next == p {
			return false
		}
		p = next
	}
}

// resolveReal returns the real path of path. Links are resolved in the nearest existing ancestor,
// and the components below it, which do not exist yet, are appended unchanged. A dangling link is
// refused, because creating a directory through it would create the link's target.
func resolveReal(path string) (string, error) {
	p := filepath.Clean(path)
	var missing []string
	for {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				real = filepath.Join(real, missing[i])
			}
			return real, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if fi, lerr := os.Lstat(p); lerr == nil && isReparsePoint(fi) {
			return "", fmt.Errorf("%s 是悬空的符号链接或连接点，拒绝", p)
		}
		next := filepath.Dir(p)
		if next == p {
			return "", err
		}
		missing = append(missing, filepath.Base(p))
		p = next
	}
}

// isReparsePoint reports whether fi is a symbolic link, or a Windows junction or other reparse point,
// which Go reports as an irregular file.
func isReparsePoint(fi fs.FileInfo) bool {
	return fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0
}

// createBackupDir creates backupPath and any missing parents one component at a time. Each new
// component is checked against the protected trees before and after os.Mkdir. If a component lands
// inside a protected tree, for example because an ancestor was swapped for a link after the first
// check, the components this call created are removed again. Only empty directories are removed.
func createBackupDir(backupPath string, protected []string) error {
	var missing []string
	p := filepath.Clean(backupPath)
	for {
		if _, err := os.Lstat(p); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, p)
		next := filepath.Dir(p)
		if next == p {
			break
		}
		p = next
	}
	var created []string
	fail := func(err error) error {
		for i := len(created) - 1; i >= 0; i-- {
			_ = os.Remove(created[i])
		}
		return err
	}
	for i := len(missing) - 1; i >= 0; i-- {
		dir := missing[i]
		if err := checkNoOverlap(dir, protected, backupPath); err != nil {
			return fail(err)
		}
		if pr72BeforeMkdir != nil {
			pr72BeforeMkdir(dir)
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return fail(err)
		}
		created = append(created, dir)
		if err := checkNoOverlap(dir, protected, backupPath); err != nil {
			return fail(err)
		}
	}
	return nil
}

// pathWithin reports whether child equals parent or lies beneath it.
func pathWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// requireRegularFile refuses symbolic links, directories and other special files.
func requireRegularFile(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s 不是普通文件", path)
	}
	return nil
}

// requireDirOrAbsent accepts a real directory or no entry at all. A symbolic link is refused.
func requireDirOrAbsent(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s 不是普通目录", path)
	}
	return nil
}

// syncFile flushes a written file to stable storage before the backup counts as written.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// verifyClosurePR72 proves that a database and its content store form a valid, closed pair. It runs
// the SQLite integrity and foreign-key checks, then the required schema. It rejects symbolic links and
// special files under the object root. Every digest that a blob or pin row references must exist as a
// regular file whose SHA-256 equals its name.
func verifyClosurePR72(ctx context.Context, db *sql.DB, objectsRoot string) error {
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		return fmt.Errorf("完整性检查失败：%w", err)
	}
	if integrity != "ok" {
		return fmt.Errorf("完整性检查失败：%s", integrity)
	}
	fk, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("外键检查失败：%w", err)
	}
	dangling := fk.Next()
	if err := fk.Close(); err != nil {
		return fmt.Errorf("外键检查失败：%w", err)
	}
	if dangling {
		return errors.New("外键检查失败：存在悬空引用")
	}
	if err := validateSchema(ctx, db); err != nil {
		return err
	}
	digests := map[string]bool{}
	for _, src := range []struct{ table, query string }{
		{"blob_objects", "SELECT sha256 FROM blob_objects"},
		{"protocol_object_pins", "SELECT sha256 FROM protocol_object_pins"},
		{"protocol_live_pins", "SELECT sha256 FROM protocol_live_pins"},
		{"protocol_recovery_pins", "SELECT sha256 FROM protocol_recovery_pins"},
	} {
		exists, err := tableExists(ctx, db, src.table)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		rs, err := db.QueryContext(ctx, src.query)
		if err != nil {
			return fmt.Errorf("无法读取 %s：%w", src.table, err)
		}
		for rs.Next() {
			var d string
			if err := rs.Scan(&d); err != nil {
				_ = rs.Close()
				return err
			}
			digests[d] = true
		}
		if err := rs.Close(); err != nil {
			return err
		}
	}
	if err := rejectSpecialEntries(objectsRoot); err != nil {
		return err
	}
	for d := range digests {
		if !validDigest(d) {
			return fmt.Errorf("内容摘要格式无效：%q", d)
		}
		p := filepath.Join(objectsRoot, d[:2], d)
		if err := requireRegularFile(p); err != nil {
			return fmt.Errorf("内容对象缺失或不是普通文件：%s：%w", d, err)
		}
		got, err := fileSHA256(p)
		if err != nil {
			return err
		}
		if got != d {
			return fmt.Errorf("内容对象损坏：%s 的 SHA-256 为 %s", d, got)
		}
	}
	return nil
}

func tableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&n); err != nil {
		return false, fmt.Errorf("无法读取表结构：%w", err)
	}
	return n > 0, nil
}

func validDigest(d string) bool {
	if len(d) != 64 {
		return false
	}
	for _, c := range d {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// rejectSpecialEntries fails on any entry under root that is neither a regular file nor a directory.
func rejectSpecialEntries(root string) error {
	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Type().IsRegular() {
			return nil
		}
		return fmt.Errorf("内容存储含有符号链接或特殊文件：%s", p)
	})
}

func copyTreePR72(src, dst string) error {
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return os.MkdirAll(dst, 0o700)
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Sync(); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

func verifyBackupPR72(ctx context.Context, dbCopy string, src *sql.DB, srcObjects, dstObjects string) error {
	copyDB, err := openRawWriter(dbCopy)
	if err != nil {
		return fmt.Errorf("无法打开备份数据库：%w", err)
	}
	defer copyDB.Close()
	var integrity string
	if err := copyDB.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return fmt.Errorf("备份数据库完整性检查失败：%s %v", integrity, err)
	}
	want, err := readSchemaRows(ctx, src)
	if err != nil {
		return err
	}
	got, err := readSchemaRows(ctx, copyDB)
	if err != nil {
		return err
	}
	if len(want) != len(got) {
		return errors.New("备份的迁移记录数量不一致")
	}
	for v, r := range want {
		if got[v] != r {
			return fmt.Errorf("备份的迁移记录 %d 不一致", v)
		}
	}
	if err := verifyClosurePR72(ctx, copyDB, dstObjects); err != nil {
		return fmt.Errorf("备份不完整：%w", err)
	}
	return compareTreesPR72(srcObjects, dstObjects)
}

func compareTreesPR72(src, dst string) error {
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	hashes := map[string]string{}
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		h, err := fileSHA256(p)
		hashes[rel] = h
		return err
	})
	if err != nil {
		return err
	}
	count := 0
	err = filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dst, p)
		h, err := fileSHA256(p)
		if err != nil {
			return err
		}
		if hashes[rel] != h {
			return fmt.Errorf("备份内容文件校验不一致：%s", rel)
		}
		count++
		return nil
	})
	if err != nil {
		return err
	}
	if count != len(hashes) {
		return fmt.Errorf("备份内容文件数量不一致：源 %d，备份 %d", len(hashes), count)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// applyPR72 renames the rc rows, then applies every embedded version still missing, in order, in
// one transaction. The renamed rows keep their checksum and applied_at.
func applyPR72(ctx context.Context, db *sql.DB, shape string) error {
	main, err := EmbeddedMigrations()
	if err != nil {
		return err
	}
	byVersion := map[int]Migration{}
	for _, m := range main {
		byVersion[m.Version] = m
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if shape == "pr72-rc-16-17" {
		if _, err := tx.ExecContext(ctx, `UPDATE schema_migrations SET version=19, name=? WHERE version=17 AND name=?`, byVersion[19].Name, pr72RetentionName); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE schema_migrations SET version=18, name=? WHERE version=16 AND name=?`, byVersion[18].Name, pr72RecoveryName); err != nil {
		return err
	}
	present := map[int]bool{}
	rs, err := tx.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rs.Next() {
		var v int
		if err := rs.Scan(&v); err != nil {
			_ = rs.Close()
			return err
		}
		present[v] = true
	}
	if err := rs.Close(); err != nil {
		return err
	}
	for v := 1; v <= len(main); v++ {
		if present[v] {
			continue
		}
		m := byVersion[v]
		if pr72Fault != nil {
			if err := pr72Fault(v); err != nil {
				return err
			}
		}
		for _, stmt := range splitSQL(m.SQL) {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("执行迁移 %s 失败：%w", m.Name, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?)`, m.Version, m.Name, m.Checksum, now()); err != nil {
			return fmt.Errorf("记录迁移 %s 失败：%w", m.Name, err)
		}
	}
	after, err := readSchemaRows(ctx, tx)
	if err != nil {
		return err
	}
	if len(after) != len(main) {
		return fmt.Errorf("迁移后记录数 %d 与内嵌历史 %d 不一致", len(after), len(main))
	}
	for v := 1; v <= len(main); v++ {
		r, ok := after[v]
		if !ok || r.name != main[v-1].Name || r.checksum != main[v-1].Checksum {
			return fmt.Errorf("迁移后版本 %d 与内嵌历史不一致", v)
		}
	}
	return tx.Commit()
}
