package content

import (
	"context"
	"errors"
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
	Project       string
	SessionKey    string
	OwnerDeviceID string
	RepoKey       string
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

// Store contains only persistence operations required by this capability.
type Store interface {
	// AdmitBlobUpload decides one admission in a single write transaction. A
	// matching unexpired upload (same owner, repo, project, session, kind, size
	// and hash) is reused and renewed, and requested.PartSize is ignored. A new
	// upload is inserted only after the owner-count, owner-bytes and global-bytes
	// quotas pass. The bool reports reuse.
	AdmitBlobUpload(ctx context.Context, requested BlobUpload, now time.Time, policy UploadPolicy) (BlobUpload, bool, error)
	// RefreshBlobUploadExpiry raises the expiry of an upload that is still
	// unexpired at now. It never lowers the expiry and never revives an expired row.
	RefreshBlobUploadExpiry(ctx context.Context, uploadID string, now, expires time.Time) error
	// DeleteExpiredBlobUpload deletes an upload only if it is still expired at
	// now, so a renewal that lands first is kept. The bool reports deletion.
	DeleteExpiredBlobUpload(ctx context.Context, uploadID string, now time.Time) (bool, error)
	GetBlobUpload(ctx context.Context, uploadID string) (BlobUpload, bool, error)
	ListBlobParts(ctx context.Context, uploadID string) ([]BlobPart, error)
	PutBlobPart(ctx context.Context, p BlobPart) error
	DeleteBlobUpload(ctx context.Context, uploadID string) error
	ExpiredBlobUploads(ctx context.Context, now time.Time) ([]string, error)
	GetBlobObject(ctx context.Context, sha256 string) (BlobObject, bool, error)
	ListBlobObjects(ctx context.Context) ([]BlobObject, error)
	ListBlobRefs(ctx context.Context, sha256 string) ([]BlobRef, error)
	ListAllBlobRefs(ctx context.Context) ([]BlobRef, error)
	FinishBlobUpload(ctx context.Context, uploadID string, object BlobObject, ref BlobRef, now time.Time) (bool, error)
	ReverifyBlobObject(ctx context.Context, sha256 string, now time.Time) error
}
