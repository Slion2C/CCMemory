package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"agentrepo/internal/handoff"
)

// HandoffByRequest resolves a client idempotency key. An empty key never
// matches, because it is not a usable idempotency key.
func (s *Store) HandoffByRequest(ctx context.Context, requestID string) (handoff.Record, bool, error) {
	if requestID == "" {
		return handoff.Record{}, false, nil
	}
	row := s.read.QueryRowContext(ctx,
		`SELECT `+handoffColumns+` FROM handoffs WHERE request_id = ?`, requestID)
	record, err := scanHandoff(row)
	if errors.Is(err, sql.ErrNoRows) {
		return handoff.Record{}, false, nil
	}
	if err != nil {
		return handoff.Record{}, false, fmt.Errorf("无法读取交接请求：%w", err)
	}
	return record, true, nil
}

// HandoffEvents returns the append-only audit trail of one handoff, oldest
// first. There is no corresponding update or delete method.
func (s *Store) HandoffEvents(ctx context.Context, handoffID string) ([]handoff.Event, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT id, handoff_id, action, actor_id, device_id,
			from_status, to_status, failure_code, summary_sha256, created_at
		FROM handoff_events WHERE handoff_id = ?
		ORDER BY created_at, id
	`, handoffID)
	if err != nil {
		return nil, fmt.Errorf("无法读取交接审计事件：%w", err)
	}
	defer rows.Close()
	out := []handoff.Event{}
	for rows.Next() {
		var (
			event                           handoff.Event
			action, from, to, failure, when string
		)
		if err := rows.Scan(&event.ID, &event.HandoffID, &action, &event.ActorID, &event.DeviceID,
			&from, &to, &failure, &event.SummarySHA256, &when); err != nil {
			return nil, err
		}
		event.Action = handoff.EventAction(action)
		event.FromStatus = handoff.Status(from)
		event.ToStatus = handoff.Status(to)
		event.FailureCode = handoff.FailureCode(failure)
		created, err := parseStamp(when)
		if err != nil {
			return nil, fmt.Errorf("无法解析交接事件时间：%w", err)
		}
		event.CreatedAt = created
		out = append(out, event)
	}
	return out, rows.Err()
}

// CreateHandoffWithEvent inserts the record and its creation audit event in one
// transaction. A duplicate active source or request id rolls both back.
func (s *Store) CreateHandoffWithEvent(ctx context.Context, record handoff.Record, event handoff.Event) error {
	if err := validateHandoffEvent(record, event); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, handoffInsertSQL(), handoffArgs(record)...); err != nil {
			return handoffWriteError(err)
		}
		return insertHandoffEvent(ctx, tx, event)
	})
}

// UpdateHandoffWithEvent writes the next record and its audit event in one
// transaction, but only while the stored status still equals expected. A
// concurrent transition returns ErrConflict and writes no event; a deleted
// record returns ErrNotFound.
func (s *Store) UpdateHandoffWithEvent(ctx context.Context, record handoff.Record, expected handoff.Status, event handoff.Event) error {
	if err := validateHandoffEvent(record, event); err != nil {
		return err
	}
	args := handoffArgs(record)[1:]
	args = append(args, record.ID, string(expected))
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, handoffUpdateSQL+` AND status = ?`, args...)
		if err != nil {
			return handoffWriteError(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM handoffs WHERE id = ?`, record.ID).Scan(&exists); err != nil {
				return err
			}
			if exists == 0 {
				return handoff.ErrNotFound
			}
			return handoff.ErrConflict
		}
		return insertHandoffEvent(ctx, tx, event)
	})
}

func validateHandoffEvent(record handoff.Record, event handoff.Event) error {
	if err := record.Validate(); err != nil {
		return err
	}
	if event.ID == "" || event.HandoffID != record.ID {
		return errors.New("交接事件缺少 ID 或指向了其他交接")
	}
	switch event.Action {
	case handoff.EventCreated, handoff.EventCancelled, handoff.EventPreflightReport,
		handoff.EventStopReport, handoff.EventSummaryReport, handoff.EventRegenerated,
		handoff.EventConfirmed, handoff.EventTargetReport, handoff.EventRetried:
	default:
		return fmt.Errorf("未知交接事件动作 %q", event.Action)
	}
	if event.CreatedAt.IsZero() {
		return errors.New("交接事件缺少时间")
	}
	return nil
}

func insertHandoffEvent(ctx context.Context, tx *sql.Tx, event handoff.Event) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO handoff_events(
			id, handoff_id, action, actor_id, device_id,
			from_status, to_status, failure_code, summary_sha256, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, event.ID, event.HandoffID, string(event.Action), event.ActorID, event.DeviceID,
		string(event.FromStatus), string(event.ToStatus), string(event.FailureCode),
		event.SummarySHA256, stamp(event.CreatedAt)); err != nil {
		return fmt.Errorf("无法写入交接审计事件：%w", err)
	}
	return nil
}

func (s *Store) withWriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("无法开始交接事务：%w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("无法提交交接事务：%w", err)
	}
	return nil
}
