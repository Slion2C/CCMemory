package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
)

// createTablePattern finds the first CREATE TABLE statement of a migration.
// Embedded migrations are plain SQL with one statement per table, so a regular
// expression is enough and avoids depending on a SQL parser.
var createTablePattern = regexp.MustCompile(`(?i)\bCREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_]*)`)

// requiredTablesForHistory returns the subset of requiredBackupTables that a
// backup's recorded migration history should carry. A backup made by an older
// program version legitimately lacks tables introduced by later migrations, so
// the check follows the recorded history instead of the current binary's full
// list. The mapping table -> first creating migration is derived from the
// embedded migrations, so a future migration is covered without another
// hardcoded version table.
//
// Two released history shapes rename migrations in place and must map onto the
// merged names: the PR #72 release candidate recorded recovery evidence as 0016
// and upload retention as 0017, while the merged history uses 0018 and 0019. A
// legacy main-12 history recorded the checkpoint GC SQL as 0012_checkpoint_gc.
func requiredTablesForHistory(ctx context.Context, db *sql.DB) ([]string, error) {
	migrations, err := EmbeddedMigrations()
	if err != nil {
		return nil, fmt.Errorf("无法读取备份迁移清单：%w", err)
	}
	introduction := map[string]string{}
	byVersion := make(map[int]Migration, len(migrations))
	for _, migration := range migrations {
		byVersion[migration.Version] = migration
		for _, match := range createTablePattern.FindAllStringSubmatch(migration.SQL, -1) {
			if _, ok := introduction[match[1]]; !ok {
				introduction[match[1]] = migration.Name
			}
		}
	}
	recorded := map[string]bool{}
	rows, err := db.QueryContext(ctx, `SELECT version, name, checksum FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("无法读取备份迁移版本：%w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var version int
		var name, checksum string
		if err := rows.Scan(&version, &name, &checksum); err != nil {
			return nil, fmt.Errorf("无法读取备份迁移版本：%w", err)
		}
		// The legacy checkpoint GC shape recorded the SQL bytes that now ship as
		// 0016 under a 0012 name. Mapping it back keeps checkpoint_gc_queue
		// required for that shape without requiring main's 0012 live tables.
		if version == 12 && name == "0012_checkpoint_gc.sql" {
			if merged, ok := byVersion[16]; ok && checksum == merged.Checksum {
				recorded[merged.Name] = true
				continue
			}
		}
		recorded[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("无法读取备份迁移版本：%w", err)
	}
	// PR #72 release-candidate names map onto the merged migration names that
	// create the same tables.
	if recorded["0016_recovery_evidence.sql"] {
		recorded["0018_recovery_evidence.sql"] = true
	}
	if recorded["0017_upload_retention.sql"] {
		recorded["0019_upload_retention.sql"] = true
	}

	required := make([]string, 0, len(requiredBackupTables))
	for _, table := range requiredBackupTables {
		name, createdByMigration := introduction[table]
		if !createdByMigration {
			// Tables created by the migration runner itself (schema_migrations)
			// or by non-SQL migration code are always required.
			required = append(required, table)
			continue
		}
		if recorded[name] {
			required = append(required, table)
		}
	}
	return required, nil
}
