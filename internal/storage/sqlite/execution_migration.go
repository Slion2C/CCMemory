package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func migrateExecutionEntities(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT session_key,state_json FROM executions ORDER BY session_key`)
	if err != nil {
		return err
	}
	var records []sessions.ExecutionView
	for rows.Next() {
		var key, raw string
		if err = rows.Scan(&key, &raw); err != nil {
			rows.Close()
			return err
		}
		var e sessions.ExecutionView
		if err = json.Unmarshal([]byte(raw), &e); err != nil {
			rows.Close()
			return err
		}
		if key != e.Key {
			rows.Close()
			return fmt.Errorf("执行身份不一致：%s", key)
		}
		records = append(records, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	t := &protocolTx{ctx: ctx, tx: tx}
	for _, e := range records {
		var existing int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM protocol_lineages WHERE lineage_id=?`, e.Key).Scan(&existing); err != nil {
			return err
		}
		if existing != 0 {
			return fmt.Errorf("新旧 lineage 身份冲突，未覆盖：%s", e.Key)
		}
		s, copies, journal, err := normalizeExecution(e, lineage.State{})
		if err != nil {
			return err
		}
		if s.RepoKey == "" {
			for _, copy := range copies {
				var repo string
				err := tx.QueryRowContext(ctx, `SELECT repo_key FROM sessions WHERE device_id=? AND session_key=?`, copy.DeviceID, copy.NativeKey).Scan(&repo)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if repo != "" {
					if s.RepoKey != "" && s.RepoKey != repo {
						return fmt.Errorf("conflicting execution repositories")
					}
					s.RepoKey = repo
				}
			}
		}
		if err = t.PutState(s); err != nil {
			return err
		}
		for _, c := range copies {
			if err = t.PutCopy(c); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO execution_operation_journal(lineage_id,progress_json) VALUES(?,?)`, s.ID, string(journal)); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO protocol_entity_ids(kind,id,lineage_id) SELECT CASE WHEN kind='handoff' THEN 'operation' ELSE kind END,id,session_key FROM execution_ids`); err != nil {
		return err
	}
	// Dropping only after successful normalization keeps migration atomic.
	for _, table := range []string{"execution_bindings", "execution_ids", "executions"} {
		if _, err = tx.ExecContext(ctx, `DROP TABLE `+table); err != nil {
			return err
		}
	}
	return nil
}
