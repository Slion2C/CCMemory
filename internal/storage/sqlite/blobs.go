package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	content "agentrepo/internal/content"
)

// CreateBlobUpload inserts a new resumable upload.
func (s *Store) CreateBlobUpload(ctx context.Context, u content.BlobUpload) error {
	_, err := s.write.ExecContext(ctx, `
		INSERT INTO blob_uploads (
			upload_id, sha256, size, part_size, owner_device_id, repo_key, project,
			session_key, kind, created_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, u.UploadID, u.SHA256, u.Size, u.PartSize, u.OwnerDeviceID, u.RepoKey,
		u.Project, u.SessionKey, u.Kind, stamp(u.CreatedAt), stamp(u.ExpiresAt))
	if err != nil {
		return fmt.Errorf("无法创建上传任务：%w", err)
	}
	return nil
}

// FindReusableUpload returns the newest unexpired upload with the same
// declaration. The requested part size is deliberately ignored: a resume uses
// the part size of the original upload.
func (s *Store) FindReusableUpload(ctx context.Context, sha256, owner, repoKey, project, sessionKey, kind string, size int64, now time.Time) (content.BlobUpload, bool, error) {
	row := s.read.QueryRowContext(ctx, `
		SELECT upload_id, sha256, size, part_size, owner_device_id, repo_key, project,
			session_key, kind, created_at, expires_at
		FROM blob_uploads
		WHERE sha256 = ? AND owner_device_id = ? AND repo_key = ? AND project = ?
			AND session_key = ? AND kind = ? AND size = ? AND expires_at > ?
		ORDER BY created_at DESC, upload_id DESC
		LIMIT 1
	`, sha256, owner, repoKey, project, sessionKey, kind, size, stamp(now))
	upload, err := scanBlobUpload(row)
	if errors.Is(err, sql.ErrNoRows) {
		return content.BlobUpload{}, false, nil
	}
	if err != nil {
		return content.BlobUpload{}, false, fmt.Errorf("无法读取上传任务：%w", err)
	}
	return upload, true, nil
}

// GetBlobUpload loads one upload declaration.
func (s *Store) GetBlobUpload(ctx context.Context, uploadID string) (content.BlobUpload, bool, error) {
	row := s.read.QueryRowContext(ctx, `
		SELECT upload_id, sha256, size, part_size, owner_device_id, repo_key, project,
			session_key, kind, created_at, expires_at
		FROM blob_uploads WHERE upload_id = ?
	`, uploadID)
	upload, err := scanBlobUpload(row)
	if errors.Is(err, sql.ErrNoRows) {
		return content.BlobUpload{}, false, nil
	}
	if err != nil {
		return content.BlobUpload{}, false, fmt.Errorf("无法读取上传任务：%w", err)
	}
	return upload, true, nil
}

// ListBlobParts returns the verified parts of an upload in chunk order.
func (s *Store) ListBlobParts(ctx context.Context, uploadID string) ([]content.BlobPart, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT upload_id, part_no, sha256, size, created_at
		FROM blob_parts WHERE upload_id = ? ORDER BY part_no
	`, uploadID)
	if err != nil {
		return nil, fmt.Errorf("无法读取上传分片：%w", err)
	}
	defer rows.Close()
	out := []content.BlobPart{}
	for rows.Next() {
		var part content.BlobPart
		var created string
		if err := rows.Scan(&part.UploadID, &part.PartNo, &part.SHA256, &part.Size, &created); err != nil {
			return nil, fmt.Errorf("无法读取上传分片：%w", err)
		}
		part.CreatedAt, err = parseStamp(created)
		if err != nil {
			return nil, fmt.Errorf("上传分片时间无效：%w", err)
		}
		out = append(out, part)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// PutBlobPart records a verified part. Re-uploading the same part replaces the
// row; the whole object is re-checked at completion.
func (s *Store) PutBlobPart(ctx context.Context, p content.BlobPart) error {
	// The content service passes its injected clock. A zero CreatedAt is only
	// seen from legacy callers, which keep the wall-clock behaviour.
	created := p.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	_, err := s.write.ExecContext(ctx, `
		INSERT INTO blob_parts (upload_id, part_no, sha256, size, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(upload_id, part_no) DO UPDATE SET
			sha256 = excluded.sha256,
			size = excluded.size,
			created_at = excluded.created_at
	`, p.UploadID, p.PartNo, p.SHA256, p.Size, stamp(created))
	if err != nil {
		return fmt.Errorf("无法保存上传分片：%w", err)
	}
	return nil
}

// DeleteBlobUpload removes an upload and its parts. Missing rows are not an
// error, so abort stays idempotent.
func (s *Store) DeleteBlobUpload(ctx context.Context, uploadID string) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM blob_uploads WHERE upload_id = ?`, uploadID)
	if err != nil {
		return fmt.Errorf("无法删除上传任务：%w", err)
	}
	return nil
}

// AdmitBlobUpload decides one upload admission inside one immediate write
// transaction. The writer pool has one connection and opens transactions with
// BEGIN IMMEDIATE, so concurrent admissions run one at a time and each sees the
// others' inserts. A matching unexpired upload is reused and renewed, and
// requested.PartSize is ignored so a resume keeps the original part layout.
// Quotas are checked only before a new row is inserted, so a pending upload can
// always be resumed. Quotas sum the declared sizes of unexpired rows. Expired
// rows are excluded here and removed by cleanup.
func (s *Store) AdmitBlobUpload(ctx context.Context, requested content.BlobUpload, now time.Time, policy content.UploadPolicy) (content.BlobUpload, bool, error) {
	if err := policy.Validate(); err != nil {
		return content.BlobUpload{}, false, err
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return content.BlobUpload{}, false, fmt.Errorf("无法开始上传准入：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanBlobUpload(tx.QueryRowContext(ctx, `
		SELECT upload_id, sha256, size, part_size, owner_device_id, repo_key, project,
			session_key, kind, created_at, expires_at
		FROM blob_uploads
		WHERE sha256 = ? AND owner_device_id = ? AND repo_key = ? AND project = ?
			AND session_key = ? AND kind = ? AND size = ? AND expires_at > ?
		ORDER BY created_at DESC, upload_id DESC
		LIMIT 1
	`, requested.SHA256, requested.OwnerDeviceID, requested.RepoKey, requested.Project,
		requested.SessionKey, requested.Kind, requested.Size, stamp(now)))
	switch {
	case err == nil:
		// The newest match has the latest absolute deadline, so an older match
		// cannot be resumed either. A match past its absolute deadline falls
		// through to create a new upload.
		if now.Before(policy.AbsoluteDeadline(existing.CreatedAt)) {
			expires := policy.RenewedExpiry(existing.CreatedAt, existing.ExpiresAt, now)
			if _, err := tx.ExecContext(ctx, `UPDATE blob_uploads SET expires_at = ? WHERE upload_id = ?`,
				stamp(expires), existing.UploadID); err != nil {
				return content.BlobUpload{}, false, fmt.Errorf("无法续期上传任务：%w", err)
			}
			existing.ExpiresAt = expires
			if err := tx.Commit(); err != nil {
				return content.BlobUpload{}, false, fmt.Errorf("无法提交上传准入：%w", err)
			}
			return existing, true, nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return content.BlobUpload{}, false, fmt.Errorf("无法读取上传任务：%w", err)
	}

	if err := admitQuota(ctx, tx, requested, now, policy); err != nil {
		return content.BlobUpload{}, false, err
	}
	upload := requested
	upload.CreatedAt = now
	upload.ExpiresAt = policy.InitialExpiry(now)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO blob_uploads (
			upload_id, sha256, size, part_size, owner_device_id, repo_key, project,
			session_key, kind, created_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, upload.UploadID, upload.SHA256, upload.Size, upload.PartSize, upload.OwnerDeviceID,
		upload.RepoKey, upload.Project, upload.SessionKey, upload.Kind,
		stamp(upload.CreatedAt), stamp(upload.ExpiresAt)); err != nil {
		return content.BlobUpload{}, false, fmt.Errorf("无法创建上传任务：%w", err)
	}
	if err := tx.Commit(); err != nil {
		return content.BlobUpload{}, false, fmt.Errorf("无法提交上传准入：%w", err)
	}
	return upload, false, nil
}

// admitQuota rejects a new upload that would exceed the owner-count, owner-bytes
// or global-bytes quota. It runs inside the admission transaction. Subtraction
// instead of addition keeps the size comparison free of int64 overflow.
func admitQuota(ctx context.Context, tx *sql.Tx, requested content.BlobUpload, now time.Time, policy content.UploadPolicy) error {
	var ownerCount, ownerBytes int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(size), 0) FROM blob_uploads
		WHERE owner_device_id = ? AND expires_at > ?
	`, requested.OwnerDeviceID, stamp(now)).Scan(&ownerCount, &ownerBytes); err != nil {
		return fmt.Errorf("无法统计上传配额：%w", err)
	}
	if ownerCount+1 > int64(policy.DeviceMaxUploads) {
		return &content.BlobQuotaError{Scope: content.QuotaScopeDeviceUploads,
			Limit: int64(policy.DeviceMaxUploads), InUse: ownerCount, Requested: 1}
	}
	if requested.Size > policy.DeviceMaxBytes-ownerBytes {
		return &content.BlobQuotaError{Scope: content.QuotaScopeDeviceBytes,
			Limit: policy.DeviceMaxBytes, InUse: ownerBytes, Requested: requested.Size}
	}
	if policy.GlobalMaxBytes == 0 {
		return nil
	}
	var globalBytes int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(size), 0) FROM blob_uploads WHERE expires_at > ?
	`, stamp(now)).Scan(&globalBytes); err != nil {
		return fmt.Errorf("无法统计上传配额：%w", err)
	}
	if requested.Size > policy.GlobalMaxBytes-globalBytes {
		return &content.BlobQuotaError{Scope: content.QuotaScopeGlobalBytes,
			Limit: policy.GlobalMaxBytes, InUse: globalBytes, Requested: requested.Size}
	}
	return nil
}

// RefreshBlobUploadExpiry raises an upload's expiry to expires when the upload
// is still unexpired at now and expires is later. One conditional UPDATE keeps
// the change atomic. It cannot shorten an expiry or revive an expired row. The
// caller computes expires within the absolute deadline.
func (s *Store) RefreshBlobUploadExpiry(ctx context.Context, uploadID string, now, expires time.Time) error {
	target := stamp(expires)
	if _, err := s.write.ExecContext(ctx, `
		UPDATE blob_uploads SET expires_at = ?
		WHERE upload_id = ? AND expires_at > ? AND expires_at < ?
	`, target, uploadID, stamp(now), target); err != nil {
		return fmt.Errorf("无法续期上传任务：%w", err)
	}
	return nil
}

// DeleteExpiredBlobUpload deletes an upload only if it is still expired at now.
// A renewal that committed after the expiry list was read keeps the row. The
// bool reports whether a row was deleted.
func (s *Store) DeleteExpiredBlobUpload(ctx context.Context, uploadID string, now time.Time) (bool, error) {
	res, err := s.write.ExecContext(ctx,
		`DELETE FROM blob_uploads WHERE upload_id = ? AND expires_at <= ?`, uploadID, stamp(now))
	if err != nil {
		return false, fmt.Errorf("无法删除过期上传任务：%w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ExpiredBlobUploads lists upload ids whose TTL has passed.
func (s *Store) ExpiredBlobUploads(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT upload_id FROM blob_uploads WHERE expires_at <= ?
	`, stamp(now))
	if err != nil {
		return nil, fmt.Errorf("无法读取过期上传任务：%w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// GetBlobObject loads one published object.
func (s *Store) GetBlobObject(ctx context.Context, sha256 string) (content.BlobObject, bool, error) {
	row := s.read.QueryRowContext(ctx, `
		SELECT sha256, size, created_at, verified_at FROM blob_objects WHERE sha256 = ?
	`, sha256)
	object, err := scanBlobObject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return content.BlobObject{}, false, nil
	}
	if err != nil {
		return content.BlobObject{}, false, fmt.Errorf("无法读取内容对象：%w", err)
	}
	return object, true, nil
}

// PruneUnreferenced is invoked with the Hub stopped and its directory lock held.
func (s *Store) PruneUnreferenced(ctx context.Context, remove func(string) error) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Another upload may have reclaimed a digest after an interrupted pass.
	if _, err := tx.ExecContext(ctx, `DELETE FROM checkpoint_gc_queue WHERE sha256 IN (SELECT sha256 FROM blob_objects UNION SELECT sha256 FROM blob_uploads)`); err != nil {
		return err
	}
	// Every pin table that references blob_objects with ON DELETE RESTRICT is a
	// GC barrier. Missing one makes the whole prune transaction fail with a
	// foreign-key error whenever a live/recovery pin exists.
	if _, err := tx.ExecContext(ctx, `INSERT INTO checkpoint_gc_queue SELECT sha256 FROM blob_objects o WHERE NOT EXISTS(SELECT 1 FROM blob_refs r WHERE r.sha256=o.sha256) AND NOT EXISTS(SELECT 1 FROM protocol_object_pins p WHERE p.sha256=o.sha256) AND NOT EXISTS(SELECT 1 FROM protocol_live_pins lp WHERE lp.sha256=o.sha256) AND NOT EXISTS(SELECT 1 FROM protocol_recovery_pins rp WHERE rp.sha256=o.sha256) AND NOT EXISTS(SELECT 1 FROM blob_uploads u WHERE u.sha256=o.sha256)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM blob_objects WHERE sha256 IN (SELECT sha256 FROM checkpoint_gc_queue)"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	rows, err := s.read.QueryContext(ctx, "SELECT sha256 FROM checkpoint_gc_queue")
	if err != nil {
		return err
	}
	var hashes []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			rows.Close()
			return err
		}
		hashes = append(hashes, hash)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, hash := range hashes {
		if err := remove(hash); err != nil {
			return err
		}
		if _, err := s.write.ExecContext(ctx, "DELETE FROM checkpoint_gc_queue WHERE sha256=?", hash); err != nil {
			return err
		}
	}
	return nil
}

// ListBlobObjects returns every published object.
func (s *Store) ListBlobObjects(ctx context.Context) ([]content.BlobObject, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT sha256, size, created_at, verified_at FROM blob_objects ORDER BY sha256
	`)
	if err != nil {
		return nil, fmt.Errorf("无法读取内容对象列表：%w", err)
	}
	defer rows.Close()
	out := []content.BlobObject{}
	for rows.Next() {
		object, err := scanBlobObject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, object)
	}
	return out, rows.Err()
}

// ListBlobRefs returns the references that point at one object.
func (s *Store) ListBlobRefs(ctx context.Context, sha256 string) ([]content.BlobRef, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT sha256, repo_key, project, session_key, owner_device_id, kind, created_at
		FROM blob_refs WHERE sha256 = ? ORDER BY created_at, owner_device_id
	`, sha256)
	if err != nil {
		return nil, fmt.Errorf("无法读取内容引用：%w", err)
	}
	defer rows.Close()
	return scanBlobRefs(rows)
}

// ListAllBlobRefs returns every object reference.
func (s *Store) ListAllBlobRefs(ctx context.Context) ([]content.BlobRef, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT sha256, repo_key, project, session_key, owner_device_id, kind, created_at
		FROM blob_refs ORDER BY created_at, sha256
	`)
	if err != nil {
		return nil, fmt.Errorf("无法读取内容引用：%w", err)
	}
	defer rows.Close()
	return scanBlobRefs(rows)
}

// FinishBlobUpload publishes an object, records its reference, and consumes the
// upload in one short transaction. created reports whether this call inserted
// the physical object row (false means a same-size object already existed).
// No file I/O happens inside the transaction.
func (s *Store) FinishBlobUpload(ctx context.Context, uploadID string, object content.BlobObject, ref content.BlobRef, now time.Time) (bool, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO blob_objects (sha256, size, created_at, verified_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(sha256) DO NOTHING
	`, object.SHA256, object.Size, stamp(object.CreatedAt), stamp(now))
	if err != nil {
		return false, fmt.Errorf("无法登记内容对象：%w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	created := n == 1

	var storedSize int64
	if err := tx.QueryRowContext(ctx, `SELECT size FROM blob_objects WHERE sha256 = ?`, object.SHA256).Scan(&storedSize); err != nil {
		return false, fmt.Errorf("无法读取内容对象：%w", err)
	}
	if storedSize != object.Size {
		return false, content.ErrBlobConflict
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE blob_objects SET verified_at = ? WHERE sha256 = ? AND verified_at IS NULL
	`, stamp(now), object.SHA256); err != nil {
		return false, fmt.Errorf("无法更新内容对象校验时间：%w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO blob_refs (sha256, repo_key, project, session_key, owner_device_id, kind, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(sha256, repo_key, project, session_key, owner_device_id, kind) DO NOTHING
	`, ref.SHA256, ref.RepoKey, ref.Project, ref.SessionKey, ref.OwnerDeviceID, ref.Kind, stamp(ref.CreatedAt)); err != nil {
		return false, fmt.Errorf("无法保存内容引用：%w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM blob_uploads WHERE upload_id = ?`, uploadID); err != nil {
		return false, fmt.Errorf("无法删除上传任务：%w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("无法提交内容对象：%w", err)
	}
	return created, nil
}

// ReverifyBlobObject refreshes the verified timestamp after a full-file check.
func (s *Store) ReverifyBlobObject(ctx context.Context, sha256 string, now time.Time) error {
	_, err := s.write.ExecContext(ctx, `
		UPDATE blob_objects SET verified_at = ? WHERE sha256 = ?
	`, stamp(now), sha256)
	if err != nil {
		return fmt.Errorf("无法更新内容对象校验时间：%w", err)
	}
	return nil
}

func scanBlobObject(row scanner) (content.BlobObject, error) {
	var object content.BlobObject
	var created string
	var verified sql.NullString
	if err := row.Scan(&object.SHA256, &object.Size, &created, &verified); err != nil {
		return content.BlobObject{}, err
	}
	var err error
	object.CreatedAt, err = parseStamp(created)
	if err != nil {
		return content.BlobObject{}, fmt.Errorf("内容对象时间无效：%w", err)
	}
	if verified.Valid {
		t, err := parseStamp(verified.String)
		if err != nil {
			return content.BlobObject{}, fmt.Errorf("内容对象校验时间无效：%w", err)
		}
		object.VerifiedAt = &t
	}
	return object, nil
}

func scanBlobUpload(row scanner) (content.BlobUpload, error) {
	var upload content.BlobUpload
	var created, expires string
	if err := row.Scan(
		&upload.UploadID, &upload.SHA256, &upload.Size, &upload.PartSize,
		&upload.OwnerDeviceID, &upload.RepoKey, &upload.Project, &upload.SessionKey, &upload.Kind,
		&created, &expires,
	); err != nil {
		return content.BlobUpload{}, err
	}
	var err error
	if upload.CreatedAt, err = parseStamp(created); err != nil {
		return content.BlobUpload{}, fmt.Errorf("上传任务时间无效：%w", err)
	}
	if upload.ExpiresAt, err = parseStamp(expires); err != nil {
		return content.BlobUpload{}, fmt.Errorf("上传任务时间无效：%w", err)
	}
	return upload, nil
}

func scanBlobRefs(rows *sql.Rows) ([]content.BlobRef, error) {
	out := []content.BlobRef{}
	for rows.Next() {
		var ref content.BlobRef
		var created string
		if err := rows.Scan(&ref.SHA256, &ref.RepoKey, &ref.Project, &ref.SessionKey, &ref.OwnerDeviceID, &ref.Kind, &created); err != nil {
			return nil, fmt.Errorf("无法读取内容引用：%w", err)
		}
		t, err := parseStamp(created)
		if err != nil {
			return nil, fmt.Errorf("内容引用时间无效：%w", err)
		}
		ref.CreatedAt = t
		out = append(out, ref)
	}
	return out, rows.Err()
}
