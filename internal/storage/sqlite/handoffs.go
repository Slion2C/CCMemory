package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"agentrepo/internal/handoff"
)

var _ handoff.Repository = (*Store)(nil)

const handoffColumns = `
	id, request_id, status, failure_code, failure_message, attempt,
	source_lineage_id, source_title, source_agent, source_device_id, source_cwd,
	source_repo_key, source_commit, source_preflight, source_preflight_message,
	target_preflight, target_preflight_message, source_copy_id,
	cut_id, source_head, source_adapter_version,
	target_lineage_id, target_agent, target_device_id, target_cwd,
	target_copy_id, target_native_key, target_thread_id, target_home_id,
	target_file_instance_id, target_native_path,
	summary_sha256, summary_bytes, summary_tokens_estimated,
	skill_version, redaction_rule_version, redaction_count,
	created_at, updated_at, ready_at`

const activeHandoffStatuses = `('requested', 'preflighting', 'stopping', 'summarizing', 'summary_ready', 'target_creating')`

const handoffUpdateSQL = `
	UPDATE handoffs SET
		request_id = ?, status = ?, failure_code = ?, failure_message = ?, attempt = ?,
		source_lineage_id = ?, source_title = ?, source_agent = ?, source_device_id = ?, source_cwd = ?,
		source_repo_key = ?, source_commit = ?, source_preflight = ?, source_preflight_message = ?,
		target_preflight = ?, target_preflight_message = ?, source_copy_id = ?,
		cut_id = ?, source_head = ?, source_adapter_version = ?,
		target_lineage_id = ?, target_agent = ?, target_device_id = ?, target_cwd = ?,
		target_copy_id = ?, target_native_key = ?, target_thread_id = ?, target_home_id = ?,
		target_file_instance_id = ?, target_native_path = ?,
		summary_sha256 = ?, summary_bytes = ?, summary_tokens_estimated = ?,
		skill_version = ?, redaction_rule_version = ?, redaction_count = ?,
		created_at = ?, updated_at = ?, ready_at = ?
	WHERE id = ?`

func handoffInsertSQL() string {
	return `INSERT INTO handoffs (` + handoffColumns + `) VALUES (` +
		strings.Repeat("?, ", 39) + "?)"
}

// CreateHandoff persists a new record. The partial unique index rejects a
// second active handoff for the same source lineage.
func (s *Store) CreateHandoff(ctx context.Context, record handoff.Record) error {
	if err := record.Validate(); err != nil {
		return err
	}
	_, err := s.write.ExecContext(ctx, handoffInsertSQL(), handoffArgs(record)...)
	if err != nil {
		return handoffWriteError(err)
	}
	return nil
}

// UpdateHandoff replaces every mutable field. It returns ErrNotFound when the
// record does not exist and ErrActiveConflict when reactivating a failed record
// would create a second active handoff for the source lineage.
func (s *Store) UpdateHandoff(ctx context.Context, record handoff.Record) error {
	if err := record.Validate(); err != nil {
		return err
	}
	args := handoffArgs(record)[1:]
	args = append(args, record.ID)
	res, err := s.write.ExecContext(ctx, handoffUpdateSQL, args...)
	if err != nil {
		return handoffWriteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return handoff.ErrNotFound
	}
	return nil
}

// Handoff reads one record by ID.
func (s *Store) Handoff(ctx context.Context, id string) (handoff.Record, error) {
	row := s.read.QueryRowContext(ctx, `SELECT `+handoffColumns+` FROM handoffs WHERE id = ?`, id)
	record, err := scanHandoff(row)
	if errors.Is(err, sql.ErrNoRows) {
		return handoff.Record{}, handoff.ErrNotFound
	}
	return record, err
}

// HandoffsBySource lists every handoff for a source lineage, newest first.
func (s *Store) HandoffsBySource(ctx context.Context, sourceLineageID string) ([]handoff.Record, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT `+handoffColumns+` FROM handoffs
		WHERE source_lineage_id = ?
		ORDER BY created_at DESC, id DESC
	`, sourceLineageID)
	if err != nil {
		return nil, fmt.Errorf("无法读取交接记录：%w", err)
	}
	defer rows.Close()
	out := make([]handoff.Record, 0)
	for rows.Next() {
		record, err := scanHandoff(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, record)
	}
	return out, rows.Err()
}

// ActiveHandoff returns the in-progress handoff for a source lineage, if any.
func (s *Store) ActiveHandoff(ctx context.Context, sourceLineageID string) (handoff.Record, bool, error) {
	row := s.read.QueryRowContext(ctx, `
		SELECT `+handoffColumns+` FROM handoffs
		WHERE source_lineage_id = ? AND status IN `+activeHandoffStatuses+`
	`, sourceLineageID)
	record, err := scanHandoff(row)
	if errors.Is(err, sql.ErrNoRows) {
		return handoff.Record{}, false, nil
	}
	if err != nil {
		return handoff.Record{}, false, err
	}
	return record, true, nil
}

// AssignedHandoffs lists active handoffs this device holds a role in, oldest
// first. Terminal records are excluded because the Hub is their only state
// authority; a Runner must not replay old work.
func (s *Store) AssignedHandoffs(ctx context.Context, deviceID string) ([]handoff.Record, error) {
	if deviceID == "" {
		return []handoff.Record{}, nil
	}
	rows, err := s.read.QueryContext(ctx, `
		SELECT `+handoffColumns+` FROM handoffs
		WHERE status IN `+activeHandoffStatuses+`
			AND (source_device_id = ? OR target_device_id = ?)
		ORDER BY created_at, id
	`, deviceID, deviceID)
	if err != nil {
		return nil, fmt.Errorf("无法读取本设备交接任务：%w", err)
	}
	defer rows.Close()
	out := make([]handoff.Record, 0)
	for rows.Next() {
		record, err := scanHandoff(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, record)
	}
	return out, rows.Err()
}

func handoffArgs(record handoff.Record) []any {
	var target any
	if record.TargetLineageID != "" {
		target = record.TargetLineageID
	}
	return []any{
		record.ID, record.RequestID, string(record.Status), string(record.FailureCode), record.FailureMessage, record.Attempt,
		record.SourceLineageID, record.SourceTitle, record.SourceAgent, record.SourceDeviceID, record.SourceCWD,
		record.SourceRepoKey, record.SourceCommit, string(record.SourcePreflight), record.SourcePreflightMessage,
		string(record.TargetPreflight), record.TargetPreflightMessage, record.SourceCopyID,
		record.CutID, record.SourceHead, record.SourceAdapterVersion,
		target, record.TargetAgent, record.TargetDeviceID, record.TargetCwd,
		record.TargetCopyID, record.TargetNativeKey, record.TargetThreadID, record.TargetHomeID,
		record.TargetFileInstanceID, record.TargetNativePath,
		record.SummarySHA256, record.SummaryBytes, record.SummaryTokensEstimated,
		record.SkillVersion, record.RedactionRuleVersion, record.RedactionCount,
		stamp(record.CreatedAt), stamp(record.UpdatedAt), stampOptional(record.ReadyAt),
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanHandoff(row rowScanner) (handoff.Record, error) {
	var (
		record                           handoff.Record
		status, failureCode              string
		sourcePreflight, targetPreflight string
		targetLineage                    sql.NullString
		createdAt, updatedAt             string
		readyAt                          string
	)
	if err := row.Scan(
		&record.ID, &record.RequestID, &status, &failureCode, &record.FailureMessage, &record.Attempt,
		&record.SourceLineageID, &record.SourceTitle, &record.SourceAgent, &record.SourceDeviceID, &record.SourceCWD,
		&record.SourceRepoKey, &record.SourceCommit, &sourcePreflight, &record.SourcePreflightMessage,
		&targetPreflight, &record.TargetPreflightMessage, &record.SourceCopyID,
		&record.CutID, &record.SourceHead, &record.SourceAdapterVersion,
		&targetLineage, &record.TargetAgent, &record.TargetDeviceID, &record.TargetCwd,
		&record.TargetCopyID, &record.TargetNativeKey, &record.TargetThreadID, &record.TargetHomeID,
		&record.TargetFileInstanceID, &record.TargetNativePath,
		&record.SummarySHA256, &record.SummaryBytes, &record.SummaryTokensEstimated,
		&record.SkillVersion, &record.RedactionRuleVersion, &record.RedactionCount,
		&createdAt, &updatedAt, &readyAt,
	); err != nil {
		return handoff.Record{}, err
	}
	record.Status = handoff.Status(status)
	record.FailureCode = handoff.FailureCode(failureCode)
	record.SourcePreflight = handoff.PreflightStatus(sourcePreflight)
	record.TargetPreflight = handoff.PreflightStatus(targetPreflight)
	record.TargetLineageID = targetLineage.String
	var err error
	if record.CreatedAt, err = parseStamp(createdAt); err != nil {
		return handoff.Record{}, fmt.Errorf("无法解析交接创建时间：%w", err)
	}
	if record.UpdatedAt, err = parseStamp(updatedAt); err != nil {
		return handoff.Record{}, fmt.Errorf("无法解析交接更新时间：%w", err)
	}
	if record.ReadyAt, err = parseStamp(readyAt); err != nil {
		return handoff.Record{}, fmt.Errorf("无法解析交接完成时间：%w", err)
	}
	return record, nil
}

func stampOptional(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return stamp(t)
}

// handoffWriteError maps the active-source partial unique index to a domain
// conflict, while keeping other storage errors distinguishable.
func handoffWriteError(err error) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	if strings.Contains(message, "UNIQUE constraint failed: handoffs.source_lineage_id") ||
		strings.Contains(message, "handoffs_active_source") {
		return fmt.Errorf("%w：%v", handoff.ErrActiveConflict, err)
	}
	return fmt.Errorf("无法写入交接记录：%w", err)
}
