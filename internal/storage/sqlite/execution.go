package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"agentrepo/internal/sessions"
)

func fenceHistory(ctx context.Context, tx *sql.Tx, device, native string, claim *sessions.RunClaim) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT e.state_json FROM execution_bindings b JOIN executions e ON e.session_key=b.session_key WHERE b.device_id=? AND b.native_key=?`, device, native).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		if claim != nil {
			return sessions.ErrExecutionFenced
		}
		return nil
	}
	if err != nil {
		return err
	}
	if claim == nil || claim.DeviceID != device {
		return sessions.ErrExecutionFenced
	}
	var e sessions.Execution
	if err = json.Unmarshal([]byte(raw), &e); err != nil {
		return err
	}
	return e.Fence(*claim, true)
}

func (s *Store) ReadExecution(ctx context.Context, key string) (sessions.Execution, error) {
	if err := ctx.Err(); err != nil {
		return sessions.Execution{}, err
	}
	ctx = context.WithoutCancel(ctx)
	var raw string
	err := s.read.QueryRowContext(ctx, `SELECT state_json FROM executions WHERE session_key=?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Execution{}, sessions.ErrExecutionMissing
	}
	var e sessions.Execution
	if err == nil {
		err = json.Unmarshal([]byte(raw), &e)
	}
	return e, err
}

func (s *Store) ListExecutions(ctx context.Context) ([]sessions.Execution, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// modernc v1.39 can discard an allocated driver.Rows when cancellation
	// races SELECT completion, leaving its statement/file open after DB.Close.
	// Finish these short local operations once admitted. The DB busy timeout
	// bounds lock waits, and Hub shutdown joins handlers before closing SQLite.
	ctx = context.WithoutCancel(ctx)
	rows, err := s.read.QueryContext(ctx, `SELECT state_json FROM executions ORDER BY session_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sessions.Execution{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var e sessions.Execution
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ChangeExecution(ctx context.Context, key string, change func(*sessions.Execution) error) (sessions.Execution, error) {
	if err := ctx.Err(); err != nil {
		return sessions.Execution{}, err
	}
	ctx = context.WithoutCancel(ctx)
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return sessions.Execution{}, err
	}
	defer tx.Rollback()
	e := sessions.Execution{Key: key}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT state_json FROM executions WHERE session_key=?`, key).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return e, err
	}
	if err == nil {
		if err = json.Unmarshal([]byte(raw), &e); err != nil {
			return e, err
		}
	}
	var previous sessions.Execution
	if raw != "" {
		if err = json.Unmarshal([]byte(raw), &previous); err != nil {
			return e, err
		}
	}
	if err = change(&e); err != nil {
		return e, err
	}
	// Validate final-history evidence against the durable cursor in the SAME
	// writer transaction used to publish readiness/advance ownership.
	for _, h := range e.Handoffs {
		if h.Evidence == nil {
			continue
		}
		if previous.Handoffs[h.ID].Evidence != nil {
			continue
		}
		r := e.Runs[h.SourceRun]
		p := h.Evidence
		var offset int64
		var head string
		err = tx.QueryRowContext(ctx, `SELECT committed_offset,file_head_hash FROM session_sync_cursors WHERE device_id=? AND session_key=?`, r.DeviceID, r.NativeKey).Scan(&offset, &head)
		if err != nil || offset != p.HistoryOffset || head != p.HistoryHead {
			return e, sessions.ErrExecutionConflict
		}
	}
	data, err := json.Marshal(e)
	if err != nil {
		return e, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO executions(session_key,state_json) VALUES(?,?) ON CONFLICT(session_key) DO UPDATE SET state_json=excluded.state_json`, key, string(data)); err != nil {
		return e, err
	}
	bind := func(r sessions.Run) error {
		var old string
		if err := tx.QueryRowContext(ctx, `SELECT session_key FROM execution_bindings WHERE native_key=? AND session_key<>? LIMIT 1`, r.NativeKey, key).Scan(&old); err == nil {
			return sessions.ErrExecutionConflict
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT session_key FROM execution_bindings WHERE device_id=? AND native_key=?`, r.DeviceID, r.NativeKey).Scan(&old)
		if err == nil && old != key {
			return sessions.ErrExecutionConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO execution_bindings(device_id,native_key,session_key) VALUES(?,?,?)`, r.DeviceID, r.NativeKey, key)
		return err
	}
	reserve := func(kind, id string) error {
		var old string
		err := tx.QueryRowContext(ctx, `SELECT session_key FROM execution_ids WHERE kind=? AND id=?`, kind, id).Scan(&old)
		if err == nil && old != key {
			return sessions.ErrExecutionConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO execution_ids(kind,id,session_key) VALUES(?,?,?)`, kind, id, key)
		return err
	}
	for _, r := range e.Runs {
		if err = bind(r); err != nil {
			return e, err
		}
		if err = reserve("run", r.ID); err != nil {
			return e, err
		}
	}
	for _, h := range e.Handoffs {
		if err = bind(h.Target); err != nil {
			return e, err
		}
		if err = reserve("run", h.Target.ID); err != nil {
			return e, err
		}
		if err = reserve("handoff", h.ID); err != nil {
			return e, err
		}
	}
	if e.Transfer != nil {
		if err = reserve("handoff", e.Transfer.ID); err != nil {
			return e, err
		}
		if err = reserve("run", e.Transfer.Target.ID); err != nil {
			return e, err
		}
	}
	return e, tx.Commit()
}
