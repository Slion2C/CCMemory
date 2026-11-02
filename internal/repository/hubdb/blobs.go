package hubdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrBlobConflict means a physical object already exists but its recorded size
// differs from the upload's declared size. The existing object is never
// overwritten.
var ErrBlobConflict = errors.New("已有同名内容对象与上传声明不一致")

// BlobObject is one published content-addressed file.
type BlobObject struct {
	SHA256     string
	Size       int64
	CreatedAt  time.Time
	VerifiedAt *time.Time
}

// BlobRef grants one caller scope (project, optional session, optional owner
// device) access to an object.
type BlobRef struct {
	SHA256        string
	RepoKey       string
	Project       string
	SessionKey    string
	OwnerDeviceID string
	Kind          string
	CreatedAt     time.Time
}

// BlobUpload is a resumable upload declaration.
type BlobUpload struct {
	UploadID      string
	SHA256        string
	Size          int64
	PartSize      int64
	OwnerDeviceID string
	RepoKey       string
	Project       string
	SessionKey    string
	Kind          string
	CreatedAt     time.Time
	ExpiresAt     time.Time
}

// BlobPart is one verified chunk of an upload.
type BlobPart struct {
	UploadID  string
	PartNo    int
	SHA256    string
	Size      int64
	CreatedAt time.Time
}

// CreateBlobUpload inserts a new resumable upload.
func (s *Store) CreateBlobUpload(ctx context.Context, u BlobUpload) error {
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
func (s *Store) FindReusableUpload(ctx context.Context, sha256, owner, repoKey, project, sessionKey, kind string, size int64, now time.Time) (BlobUpload, bool, error) {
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
		return BlobUpload{}, false, nil
	}
	if err != nil {
		return BlobUpload{}, false, fmt.Errorf("无法读取上传任务：%w", err)
	}
	return upload, true, nil
}

// GetBlobUpload loads one upload declaration.
func (s *Store) GetBlobUpload(ctx context.Context, uploadID string) (BlobUpload, bool, error) {
	row := s.read.QueryRowContext(ctx, `
		SELECT upload_id, sha256, size, part_size, owner_device_id, repo_key, project,
			session_key, kind, created_at, expires_at
		FROM blob_uploads WHERE upload_id = ?
	`, uploadID)
	upload, err := scanBlobUpload(row)
	if errors.Is(err, sql.ErrNoRows) {
		return BlobUpload{}, false, nil
	}
	if err != nil {
		return BlobUpload{}, false, fmt.Errorf("无法读取上传任务：%w", err)
	}
	return upload, true, nil
}

// ListBlobParts returns the verified parts of an upload in chunk order.
func (s *Store) ListBlobParts(ctx context.Context, uploadID string) ([]BlobPart, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT upload_id, part_no, sha256, size, created_at
		FROM blob_parts WHERE upload_id = ? ORDER BY part_no
	`, uploadID)
	if err != nil {
		return nil, fmt.Errorf("无法读取上传分片：%w", err)
	}
	defer rows.Close()
	out := []BlobPart{}
	for rows.Next() {
		var part BlobPart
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
func (s *Store) PutBlobPart(ctx context.Context, p BlobPart) error {
	_, err := s.write.ExecContext(ctx, `
		INSERT INTO blob_parts (upload_id, part_no, sha256, size, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(upload_id, part_no) DO UPDATE SET
			sha256 = excluded.sha256,
			size = excluded.size,
			created_at = excluded.created_at
	`, p.UploadID, p.PartNo, p.SHA256, p.Size, stamp(time.Now()))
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
func (s *Store) GetBlobObject(ctx context.Context, sha256 string) (BlobObject, bool, error) {
	row := s.read.QueryRowContext(ctx, `
		SELECT sha256, size, created_at, verified_at FROM blob_objects WHERE sha256 = ?
	`, sha256)
	object, err := scanBlobObject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return BlobObject{}, false, nil
	}
	if err != nil {
		return BlobObject{}, false, fmt.Errorf("无法读取内容对象：%w", err)
	}
	return object, true, nil
}

// ListBlobObjects returns every published object.
func (s *Store) ListBlobObjects(ctx context.Context) ([]BlobObject, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT sha256, size, created_at, verified_at FROM blob_objects ORDER BY sha256
	`)
	if err != nil {
		return nil, fmt.Errorf("无法读取内容对象列表：%w", err)
	}
	defer rows.Close()
	out := []BlobObject{}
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
func (s *Store) ListBlobRefs(ctx context.Context, sha256 string) ([]BlobRef, error) {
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
func (s *Store) ListAllBlobRefs(ctx context.Context) ([]BlobRef, error) {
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
func (s *Store) FinishBlobUpload(ctx context.Context, uploadID string, object BlobObject, ref BlobRef, now time.Time) (bool, error) {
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
		return false, ErrBlobConflict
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

func scanBlobObject(row scanner) (BlobObject, error) {
	var object BlobObject
	var created string
	var verified sql.NullString
	if err := row.Scan(&object.SHA256, &object.Size, &created, &verified); err != nil {
		return BlobObject{}, err
	}
	var err error
	object.CreatedAt, err = parseStamp(created)
	if err != nil {
		return BlobObject{}, fmt.Errorf("内容对象时间无效：%w", err)
	}
	if verified.Valid {
		t, err := parseStamp(verified.String)
		if err != nil {
			return BlobObject{}, fmt.Errorf("内容对象校验时间无效：%w", err)
		}
		object.VerifiedAt = &t
	}
	return object, nil
}

func scanBlobUpload(row scanner) (BlobUpload, error) {
	var upload BlobUpload
	var created, expires string
	if err := row.Scan(
		&upload.UploadID, &upload.SHA256, &upload.Size, &upload.PartSize,
		&upload.OwnerDeviceID, &upload.RepoKey, &upload.Project, &upload.SessionKey, &upload.Kind,
		&created, &expires,
	); err != nil {
		return BlobUpload{}, err
	}
	var err error
	if upload.CreatedAt, err = parseStamp(created); err != nil {
		return BlobUpload{}, fmt.Errorf("上传任务时间无效：%w", err)
	}
	if upload.ExpiresAt, err = parseStamp(expires); err != nil {
		return BlobUpload{}, fmt.Errorf("上传任务时间无效：%w", err)
	}
	return upload, nil
}

func scanBlobRefs(rows *sql.Rows) ([]BlobRef, error) {
	out := []BlobRef{}
	for rows.Next() {
		var ref BlobRef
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
