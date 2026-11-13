package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agentrepo/internal/sessions"
)

// ErrApprovalMissing reports an unknown approval id.
var ErrApprovalMissing = sessions.ErrApprovalMissing

// PutApproval stores one pending prompt. The request is immutable once written:
// a second insert under the same id is accepted only when it is byte-identical,
// so a retried Runner upload cannot rewrite the command a phone is about to see.
func (s *Store) PutApproval(ctx context.Context, request sessions.ApprovalRequest, now time.Time) (sessions.ApprovalRequest, error) {
	if err := sessions.ValidateApprovalRequest(request, now); err != nil {
		return sessions.ApprovalRequest{}, err
	}
	digest, err := approvalDigestOf(request)
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	request.State = sessions.ApprovalPending
	request.Digest = digest
	request.CreatedAt = now.UTC()
	request.ExpiresAt = request.ExpiresAt.UTC()

	raw, err := json.Marshal(request)
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return sessions.ApprovalRequest{}, fmt.Errorf("无法开始审批事务：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existing string
	err = tx.QueryRowContext(ctx, `SELECT state_json FROM execution_approvals WHERE approval_id = ?`, request.ID).Scan(&existing)
	switch {
	case err == nil:
		// A retry of the same prompt must be accepted, not answered with a
		// conflict: CreatedAt is stamped here, so the stored copy always differs
		// from the incoming bytes on that one field.
		var stored sessions.ApprovalRequest
		if json.Unmarshal([]byte(existing), &stored) != nil {
			return sessions.ApprovalRequest{}, sessions.ErrApprovalConflict
		}
		stored.CreatedAt = request.CreatedAt
		normalized, err := json.Marshal(stored)
		if err != nil {
			return sessions.ApprovalRequest{}, err
		}
		if string(normalized) != string(raw) {
			return sessions.ApprovalRequest{}, sessions.ErrApprovalConflict
		}
		return request, nil
	case !errors.Is(err, sql.ErrNoRows):
		return sessions.ApprovalRequest{}, fmt.Errorf("无法读取审批：%w", err)
	}

	// Only prompts that are still live count against the cap. An expired row keeps
	// its pending state until it is swept, and counting it here would let a Run
	// permanently fill its quota with prompts nobody can answer.
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM execution_approvals WHERE run_id = ? AND state = ? AND expires_at > ?`,
		request.RunID, sessions.ApprovalPending, stamp(now)).Scan(&pending); err != nil {
		return sessions.ApprovalRequest{}, fmt.Errorf("无法统计审批：%w", err)
	}
	if pending >= sessions.MaxApprovalPerRun {
		return sessions.ApprovalRequest{}, fmt.Errorf("%w：每个运行最多 %d 个待处理审批", sessions.ErrApprovalInvalid, sessions.MaxApprovalPerRun)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO execution_approvals (
			approval_id, session_key, run_id, device_id, runtime_id, revision,
			digest, state, decision, decided_by, expires_at, state_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?)
	`, request.ID, request.SessionKey, request.RunID, request.DeviceID, request.RuntimeID,
		request.Revision, request.Digest, request.State, stamp(request.ExpiresAt), string(raw)); err != nil {
		return sessions.ApprovalRequest{}, fmt.Errorf("无法保存审批：%w", err)
	}
	if err := tx.Commit(); err != nil {
		return sessions.ApprovalRequest{}, fmt.Errorf("无法提交审批：%w", err)
	}
	return request, nil
}

// Approval returns one prompt by id.
func (s *Store) Approval(ctx context.Context, id string) (sessions.ApprovalRequest, error) {
	var raw string
	err := s.read.QueryRowContext(ctx, `SELECT state_json FROM execution_approvals WHERE approval_id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ApprovalRequest{}, ErrApprovalMissing
	}
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	var request sessions.ApprovalRequest
	if err := json.Unmarshal([]byte(raw), &request); err != nil {
		return sessions.ApprovalRequest{}, err
	}
	return request, nil
}

// Approvals lists the prompts of one session, newest first. Terminal states are
// included so a phone can show what happened, but pending ones sort first.
func (s *Store) Approvals(ctx context.Context, sessionKey string, limit int) ([]sessions.ApprovalRequest, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.read.QueryContext(ctx, `
		SELECT state_json FROM execution_approvals
		WHERE session_key = ?
		ORDER BY CASE state WHEN 'pending' THEN 0 WHEN 'decided' THEN 1 ELSE 2 END, expires_at DESC
		LIMIT ?
	`, sessionKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessions.ApprovalRequest
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var request sessions.ApprovalRequest
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			return nil, err
		}
		out = append(out, request)
	}
	return out, rows.Err()
}

// DecideApproval records exactly one human answer. The transaction re-reads the
// stored prompt, so a concurrent second phone cannot overwrite the first answer.
func (s *Store) DecideApproval(ctx context.Context, id string, revision int64, decision, by string, now time.Time) (sessions.ApprovalRequest, error) {
	return s.changeApproval(ctx, id, func(request *sessions.ApprovalRequest) error {
		return sessions.ApprovalDecide(request, revision, decision, by, now)
	}, now)
}

// ConfirmApproval records what the Agent did with a decision. Only the owning
// Runner calls it, and only for the decision it was given.
func (s *Store) ConfirmApproval(ctx context.Context, id, decision string, consumed bool, errorCode string, now time.Time) (sessions.ApprovalRequest, error) {
	return s.changeApproval(ctx, id, func(request *sessions.ApprovalRequest) error {
		return sessions.ApprovalConfirm(request, decision, consumed, errorCode, now)
	}, now)
}

func (s *Store) changeApproval(ctx context.Context, id string, change func(*sessions.ApprovalRequest) error, now time.Time) (sessions.ApprovalRequest, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return sessions.ApprovalRequest{}, fmt.Errorf("无法开始审批事务：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var raw string
	err = tx.QueryRowContext(ctx, `SELECT state_json FROM execution_approvals WHERE approval_id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ApprovalRequest{}, ErrApprovalMissing
	}
	if err != nil {
		return sessions.ApprovalRequest{}, fmt.Errorf("无法读取审批：%w", err)
	}
	var request sessions.ApprovalRequest
	if err := json.Unmarshal([]byte(raw), &request); err != nil {
		return sessions.ApprovalRequest{}, err
	}
	if err := change(&request); err != nil {
		return sessions.ApprovalRequest{}, err
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return sessions.ApprovalRequest{}, err
	}
	var decidedAt, confirmedAt any
	if request.DecidedAt != nil {
		decidedAt = stamp(*request.DecidedAt)
	}
	if request.ConfirmedAt != nil {
		confirmedAt = stamp(*request.ConfirmedAt)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE execution_approvals
		SET state = ?, decision = ?, decided_by = ?, decided_at = ?, confirmed_at = ?, error_code = ?, state_json = ?
		WHERE approval_id = ?
	`, request.State, request.Decision, request.DecidedBy, decidedAt, confirmedAt,
		request.ErrorCode, string(encoded), request.ID); err != nil {
		return sessions.ApprovalRequest{}, fmt.Errorf("无法更新审批：%w", err)
	}
	if err := tx.Commit(); err != nil {
		return sessions.ApprovalRequest{}, fmt.Errorf("无法提交审批：%w", err)
	}
	_ = now
	return request, nil
}

// ExpireApprovals moves expired pending prompts to their terminal state. It is
// best effort: a failure only delays the displayed state, never a real decision.
func (s *Store) ExpireApprovals(ctx context.Context, now time.Time) error {
	rows, err := s.read.QueryContext(ctx, `SELECT state_json FROM execution_approvals WHERE state = ? AND expires_at <= ?`,
		sessions.ApprovalPending, stamp(now))
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		var request sessions.ApprovalRequest
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, request.ID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, id := range ids {
		if _, err := s.changeApproval(ctx, id, func(request *sessions.ApprovalRequest) error {
			if request.State != sessions.ApprovalPending {
				return nil
			}
			request.State = sessions.ApprovalExpired
			return nil
		}, now); err != nil && !errors.Is(err, ErrApprovalMissing) {
			return err
		}
	}
	return nil
}

func approvalDigestOf(request sessions.ApprovalRequest) (string, error) {
	// The digest is built from the same immutable fields the phone answers.
	return sessions.ApprovalDigest(request)
}
