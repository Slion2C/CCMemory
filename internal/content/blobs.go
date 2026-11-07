package content

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	auth "agentrepo/internal/auth"
	"agentrepo/internal/sessions"
)

var (
	ErrBlobNotFound     = errors.New("对象不存在或无权访问")
	ErrUploadNotFound   = errors.New("上传任务不存在或已过期")
	ErrBlobIncomplete   = errors.New("上传分片不完整")
	ErrPartHashMismatch = errors.New("分片校验失败")
	ErrPartSizeMismatch = errors.New("分片大小不符")
	ErrBlobHashMismatch = errors.New("对象哈希校验失败，未发布")
	ErrBlobTooLarge     = errors.New("对象或分片过大")
	ErrBlobCorrupt      = errors.New("对象文件缺失或已损坏")
	ErrBlobBadRequest   = errors.New("内容上传参数无效")
)

const (
	// DefaultPartSize is the chunk size a client gets when it does not ask for
	// one. MaxPartSize bounds a single request body.
	DefaultPartSize int64 = 8 << 20
	MaxPartSize     int64 = 64 << 20
	// MaxObjectSize and MaxParts bound one object. They are admission limits,
	// not accounting for disk usage.
	MaxObjectSize int64 = 8 << 30
	MaxParts            = 10000

	cleanupInterval = 5 * time.Minute
	maxVerifyIssues = 1000
)

var (
	blobHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	blobKindPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	uploadIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// ObjectsDir is the content-addressed tree under a data directory.

// UploadsDir holds in-progress chunk directories.

// BlobCaller is the authenticated scope a blob operation runs under. DeviceID
// is set for runner device tokens; Admin and Local bypass repository scope.
type BlobCaller struct {
	Repos    []string
	DeviceID string
	Admin    bool
	Local    bool
	// Sessions is the complete directory snapshot used to resolve legacy
	// project/name grants. It is optional for callers that only have an exact
	// project identity (for example, low-level store tests).
	Sessions []sessions.Session
	// SessionsProvided distinguishes an absent directory snapshot from a
	// complete snapshot that currently contains no sessions.
	SessionsProvided bool
	// SnapshotProvidedByDevice records which owner devices have submitted a
	// complete snapshot in their current pairing generation.
	SnapshotProvidedByDevice map[string]bool
}

func (c BlobCaller) snapshotProvided() bool {
	return c.SessionsProvided || c.Sessions != nil
}

func (c BlobCaller) snapshotProvidedFor(deviceID string) bool {
	if c.SnapshotProvidedByDevice != nil {
		return c.SnapshotProvidedByDevice[deviceID]
	}
	return c.snapshotProvided()
}

func (c BlobCaller) canProject(project string) bool {
	if c.Admin || c.Local || auth.FullAccess(c.Repos) {
		return true
	}
	if !c.snapshotProvided() {
		// A legacy caller that has not supplied any snapshot may still use its
		// explicit project grant. Once a complete snapshot is supplied, even
		// an empty one, the identity must resolve through RepoKey below.
		for _, grant := range c.Repos {
			if !strings.HasPrefix(grant, "local:") && !strings.HasPrefix(grant, "git:") && grant == project {
				return true
			}
		}
		return false
	}
	for _, item := range sessions.FilterSessions(c.Sessions, c.Repos) {
		if item.Project == project && item.RepoKey != "" {
			return true
		}
	}
	return false
}

// canBlobSpec checks the identity that a new reference will carry. With a
// complete snapshot, a project path must resolve to one stable repository key
// inside the caller's grant set.
func (c BlobCaller) canBlobSpec(spec BlobSpec) bool {
	if c.Admin || c.Local || auth.FullAccess(c.Repos) {
		return true
	}
	if !c.snapshotProvided() {
		return c.canProject(spec.Project)
	}
	_, ok := c.blobRepoKey(BlobRef{
		Project:       spec.Project,
		SessionKey:    spec.SessionKey,
		OwnerDeviceID: c.DeviceID,
	})
	return ok
}

// canBlobRef authorizes the persisted repository identity and then applies the
// same device/project/session boundaries as FilterSessions. A runner's device
// boundary is checked before a wildcard grant is honored. Restricted callers
// must also prove that the owner device has submitted a snapshot in its
// current pairing generation; a missing repo key is legacy data and is never
// authorized for them.
func (c BlobCaller) canBlobRef(ref BlobRef) bool {
	if c.Admin || c.Local {
		return true
	}
	if c.DeviceID != "" && ref.OwnerDeviceID != c.DeviceID {
		return false
	}
	if auth.FullAccess(c.Repos) {
		return true
	}
	if !c.snapshotProvidedFor(ref.OwnerDeviceID) {
		// A runner may finish an upload before its first workspace frame is
		// delivered. Keep that device's own in-flight/legacy lifecycle usable;
		// browser and other restricted callers still require the owner's current
		// snapshot and therefore cannot use this path.
		return c.DeviceID != "" && ref.OwnerDeviceID == c.DeviceID && c.canProject(ref.Project)
	}
	if ref.RepoKey == "" || ref.OwnerDeviceID == "" {
		return false
	}
	for _, item := range sessions.FilterSessions(c.Sessions, c.Repos) {
		if item.RepoKey != ref.RepoKey || item.Project != ref.Project {
			continue
		}
		if ref.OwnerDeviceID != "" && item.DeviceID != ref.OwnerDeviceID {
			continue
		}
		if ref.SessionKey != "" && !blobRefSessionMatches(item, ref.SessionKey) {
			continue
		}
		if item.RepoKey != "" {
			return true
		}
	}
	return false
}

// blobRepoKey resolves the identity for a newly created reference from the
// complete snapshot already attached to the caller. It only considers
// sessions inside the caller's grant set, retaining path/device boundaries.
func (c BlobCaller) blobRepoKey(ref BlobRef) (string, bool) {
	if !c.snapshotProvided() {
		return "", true
	}
	keys := map[string]struct{}{}
	for _, item := range sessions.FilterSessions(c.Sessions, c.Repos) {
		if item.RepoKey == "" || item.Project != ref.Project {
			continue
		}
		if ref.OwnerDeviceID != "" && item.DeviceID != ref.OwnerDeviceID {
			continue
		}
		if ref.SessionKey != "" && !blobRefSessionMatches(item, ref.SessionKey) {
			continue
		}
		keys[item.RepoKey] = struct{}{}
	}
	if len(keys) != 1 {
		if c.Admin || c.Local || auth.FullAccess(c.Repos) {
			return "", true
		}
		return "", false
	}
	for key := range keys {
		return key, true
	}
	return "", false
}

func blobRefSessionMatches(item sessions.Session, key string) bool {
	if item.Key == key {
		return true
	}
	// Hub directory keys namespace remote sessions while blob declarations keep
	// the runner's native session key. Accept that one representation pair only.
	prefix := "device:" + item.DeviceID + ":"
	return strings.HasPrefix(item.Key, prefix) && strings.TrimPrefix(item.Key, prefix) == key
}

// BlobSpec is a client's upload declaration. OwnerDeviceID is ignored: the
// owner always comes from the authenticated caller.
type BlobSpec struct {
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	PartSize   int64  `json:"partSize"`
	Project    string `json:"project"`
	SessionKey string `json:"sessionKey"`
	Kind       string `json:"kind"`
}

// UploadState is returned by init and status.
type UploadState struct {
	UploadID      string    `json:"uploadId,omitempty"`
	SHA256        string    `json:"sha256"`
	Size          int64     `json:"size"`
	PartSize      int64     `json:"partSize"`
	PartCount     int       `json:"partCount"`
	UploadedParts []int     `json:"uploadedParts"`
	CreatedAt     time.Time `json:"createdAt"`
	ExpiresAt     time.Time `json:"expiresAt"`
	Deduplicated  bool      `json:"deduplicated"`
}

// CompleteResult describes a published object and its new reference.
type CompleteResult struct {
	Object       BlobObject `json:"object"`
	Ref          BlobRef    `json:"ref"`
	Deduplicated bool       `json:"deduplicated"`
}

// VerifyObject is one object's physical check result.
type VerifyObject struct {
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	OK           bool   `json:"ok"`
	ExpectedSize int64  `json:"expectedSize"`
	ActualSize   int64  `json:"actualSize"`
	Detail       string `json:"detail,omitempty"`
}

// VerifyIssue is one problem found by a full verification.
type VerifyIssue struct {
	Kind         string `json:"kind"`
	SHA256       string `json:"sha256,omitempty"`
	Path         string `json:"path,omitempty"`
	ExpectedSize int64  `json:"expectedSize,omitempty"`
	ActualSize   int64  `json:"actualSize,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

// VerifyReport is the result of checking the database against the object tree.
type VerifyReport struct {
	OK      bool `json:"ok"`
	Objects int  `json:"objects"`
	Refs    int  `json:"refs"`
	Missing int  `json:"missing"`
	Corrupt int  `json:"corrupt"`
	Orphans int  `json:"orphans"`
	// BrokenRefs counts blob_refs rows whose object row is gone entirely, so
	// objects+refs look intact while a session points at nothing.
	BrokenRefs int           `json:"brokenRefs"`
	Issues     []VerifyIssue `json:"issues"`
	CheckedAt  time.Time     `json:"checkedAt"`
}

// Blobs is the Hub-side content-addressed store. File work never runs inside a
// SQLite transaction; the physical object is published before its row commits.
type Blobs struct {
	files      Files
	objectsDir string
	uploadsDir string
	store      Store
	now        func() time.Time
	policy     UploadPolicy

	uploadLocks [256]sync.Mutex
	objectLocks [256]sync.Mutex

	cleanupMu   sync.Mutex
	lastCleanup time.Time

	renewMu       sync.Mutex
	renewFailures uint64
	lastRenewErr  error

	// cleanupEvery is the pause between managed cleanup passes. It is set to
	// cleanupInterval by newBlobs and is shortened only by tests.
	cleanupEvery time.Duration
}

// NewBlobs attaches a CAS to an open store under dataDir with DefaultUploadPolicy.
// It starts no goroutines; call RunCleanup to start the managed cleanup loop.
func NewBlobs(store Store, files Files) *Blobs {
	return newBlobs(store, files, DefaultUploadPolicy())
}

// NewBlobsWithPolicy attaches a CAS with an explicit upload retention and quota
// policy. It returns ErrUploadPolicyInvalid for a policy that cannot be enforced.
func NewBlobsWithPolicy(store Store, files Files, policy UploadPolicy) (*Blobs, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	return newBlobs(store, files, policy), nil
}

func newBlobs(store Store, files Files, policy UploadPolicy) *Blobs {
	return &Blobs{
		objectsDir:   files.ObjectsDir(),
		files:        files,
		uploadsDir:   files.UploadsDir(),
		store:        store,
		now:          time.Now,
		policy:       policy,
		cleanupEvery: cleanupInterval,
	}
}

// Policy returns the validated upload retention and quota policy in force.
func (b *Blobs) Policy() UploadPolicy { return b.policy }

// CleanupRun is a cleanup loop started by RunCleanup. The caller owns it and
// joins it with Wait or Done.
type CleanupRun struct {
	done chan struct{}
	err  error
}

// Done is closed after the loop has exited and its final error is recorded.
func (r *CleanupRun) Done() <-chan struct{} { return r.done }

// Wait blocks until the loop exits and returns the error of its last pass. A
// clean stop between passes returns nil. A pass interrupted by cancellation
// returns the context error.
func (r *CleanupRun) Wait() error {
	<-r.done
	return r.err
}

// RunCleanup starts one background loop. It runs a cleanup pass immediately,
// then one every cleanup interval, until ctx is cancelled. A failed pass does not
// stop the loop. onDone, when non-nil, receives the final pass error once, before
// Done closes. Failures of earlier passes are reported only through
// RunCleanupObserved.
func (b *Blobs) RunCleanup(ctx context.Context, onDone func(error)) *CleanupRun {
	return b.RunCleanupObserved(ctx, onDone, nil)
}

// RunCleanupObserved is RunCleanup with a per-pass observer. observe, when
// non-nil, is called after every pass with the number of rows removed and that
// pass's error. It runs on the loop goroutine, before the next pass and before
// onDone. Use it to log intermediate failures, since onDone sees only the final
// pass.
func (b *Blobs) RunCleanupObserved(ctx context.Context, onDone func(error), observe func(removed int, err error)) *CleanupRun {
	run := &CleanupRun{done: make(chan struct{})}
	go func() {
		var err error
		defer func() {
			run.err = err
			if onDone != nil {
				onDone(err)
			}
			close(run.done)
		}()
		ticker := time.NewTicker(b.cleanupEvery)
		defer ticker.Stop()
		for {
			var removed int
			removed, err = b.CleanupExpired(ctx)
			if observe != nil {
				observe(removed, err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return run
}

// Init admits an upload. It returns deduplicated when the caller already holds
// a matching reference, or the resumable upload otherwise.
func (b *Blobs) Init(ctx context.Context, spec BlobSpec, caller BlobCaller) (UploadState, error) {
	normalized, err := normalizeSpec(spec)
	if err != nil {
		return UploadState{}, err
	}
	if !caller.canBlobSpec(normalized) {
		return UploadState{}, auth.ErrForbidden
	}
	owner := caller.DeviceID
	repoKey, identityOK := caller.blobRepoKey(BlobRef{
		Project:       normalized.Project,
		SessionKey:    normalized.SessionKey,
		OwnerDeviceID: owner,
	})
	if !identityOK {
		return UploadState{}, auth.ErrForbidden
	}
	b.maybeCleanup(ctx)

	refs, err := b.store.ListBlobRefs(ctx, normalized.SHA256)
	if err != nil {
		return UploadState{}, err
	}
	for _, ref := range refs {
		if !allowsRef(caller, ref) {
			continue
		}
		if ref.Project != normalized.Project || ref.SessionKey != normalized.SessionKey ||
			ref.OwnerDeviceID != owner || (ref.Kind != normalized.Kind && !(strings.HasPrefix(ref.Kind, "workspace-") && strings.HasPrefix(normalized.Kind, "workspace-"))) {
			continue
		}
		if ref.RepoKey != repoKey {
			continue
		}
		object, ok, err := b.store.GetBlobObject(ctx, normalized.SHA256)
		if err != nil {
			return UploadState{}, err
		}
		if !ok || object.Size != normalized.Size {
			continue
		}
		if info, err := b.files.Stat(b.objectPath(normalized.SHA256)); err == nil && info.Size() == object.Size {
			if ref.Kind != normalized.Kind {
				ref.Kind = normalized.Kind
				ref.CreatedAt = b.now()
				if _, err = b.store.FinishBlobUpload(ctx, "", object, ref, b.now()); err != nil {
					return UploadState{}, err
				}
			}
			return UploadState{
				SHA256:        normalized.SHA256,
				Size:          object.Size,
				PartSize:      normalized.PartSize,
				PartCount:     partCount(normalized.Size, normalized.PartSize),
				UploadedParts: []int{},
				Deduplicated:  true,
			}, nil
		}
	}

	id, err := auth.NewID()
	if err != nil {
		return UploadState{}, err
	}
	now := b.now()
	// Reuse, quota and insert are one storage decision. Two identical Inits that
	// race here must share one row, so this path never reads and then creates.
	upload, reused, err := b.store.AdmitBlobUpload(ctx, BlobUpload{
		UploadID:      id,
		SHA256:        normalized.SHA256,
		Size:          normalized.Size,
		PartSize:      normalized.PartSize,
		OwnerDeviceID: owner,
		RepoKey:       repoKey,
		Project:       normalized.Project,
		SessionKey:    normalized.SessionKey,
		Kind:          normalized.Kind,
		CreatedAt:     now,
	}, now, b.policy)
	if err != nil {
		return UploadState{}, err
	}
	if reused {
		return b.state(ctx, upload)
	}
	if err := b.files.MkdirAll(b.uploadDir(upload.UploadID), 0o700); err != nil {
		_ = b.store.DeleteBlobUpload(ctx, upload.UploadID)
		return UploadState{}, fmt.Errorf("无法创建上传目录：%w", err)
	}
	return b.state(ctx, upload)
}

// Status reports which parts are safely stored and can be skipped.
func (b *Blobs) Status(ctx context.Context, uploadID string, caller BlobCaller) (UploadState, error) {
	if !uploadIDPattern.MatchString(uploadID) {
		return UploadState{}, ErrUploadNotFound
	}
	lock := b.uploadLock(uploadID)
	lock.Lock()
	defer lock.Unlock()
	upload, err := b.loadUpload(ctx, uploadID, caller)
	if err != nil {
		return UploadState{}, err
	}
	return b.state(ctx, upload)
}

// PutPart verifies one chunk and stores it. The body is streamed; a hash or
// size mismatch leaves no part file and no database row.
func (b *Blobs) PutPart(ctx context.Context, uploadID string, caller BlobCaller, partNo int, declaredSHA string, body io.Reader) (BlobPart, error) {
	if !uploadIDPattern.MatchString(uploadID) {
		return BlobPart{}, ErrUploadNotFound
	}
	declaredSHA = strings.ToLower(strings.TrimSpace(declaredSHA))
	if !blobHashPattern.MatchString(declaredSHA) {
		return BlobPart{}, fmt.Errorf("%w：缺少有效的分片哈希", ErrBlobBadRequest)
	}
	lock := b.uploadLock(uploadID)
	lock.Lock()
	defer lock.Unlock()
	upload, err := b.loadUpload(ctx, uploadID, caller)
	if err != nil {
		return BlobPart{}, err
	}
	expected, ok := partSize(upload, partNo)
	if !ok {
		return BlobPart{}, fmt.Errorf("%w：分片序号超出范围", ErrBlobBadRequest)
	}
	if err := b.files.MkdirAll(b.uploadDir(uploadID), 0o700); err != nil {
		return BlobPart{}, fmt.Errorf("无法创建上传目录：%w", err)
	}
	tmp, err := b.files.CreateTemp(b.uploadDir(uploadID), fmt.Sprintf("%d.part-*.tmp", partNo))
	if err != nil {
		return BlobPart{}, fmt.Errorf("无法写入分片：%w", err)
	}
	tmpName := tmp.Name()
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(body, expected+1))
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	if closeErr := tmp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = b.files.Remove(tmpName)
		return BlobPart{}, fmt.Errorf("无法写入分片：%w", copyErr)
	}
	if written != expected {
		_ = b.files.Remove(tmpName)
		return BlobPart{}, ErrPartSizeMismatch
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if actual != declaredSHA {
		_ = b.files.Remove(tmpName)
		return BlobPart{}, ErrPartHashMismatch
	}
	if err := b.files.Replace(tmpName, b.partPath(uploadID, partNo)); err != nil {
		_ = b.files.Remove(tmpName)
		return BlobPart{}, fmt.Errorf("无法保存分片：%w", err)
	}
	now := b.now()
	part := BlobPart{
		UploadID:  uploadID,
		PartNo:    partNo,
		SHA256:    actual,
		Size:      written,
		CreatedAt: now,
	}
	if err := b.store.PutBlobPart(ctx, part); err != nil {
		return BlobPart{}, err
	}
	b.renewUpload(ctx, upload, now)
	return part, nil
}

// renewUpload extends a pending upload after one of its parts is committed. The
// part is already durable, so PutPart still reports success. A failed renewal
// leaves the previous expiry in place, and the failure is counted for
// RenewalFailures rather than discarded.
func (b *Blobs) renewUpload(ctx context.Context, upload BlobUpload, now time.Time) {
	err := b.store.RefreshBlobUploadExpiry(ctx, upload.UploadID, now,
		b.policy.RenewedExpiry(upload.CreatedAt, upload.ExpiresAt, now))
	if err == nil {
		return
	}
	b.renewMu.Lock()
	b.renewFailures++
	b.lastRenewErr = fmt.Errorf("无法续期上传 %s：%w", upload.UploadID, err)
	b.renewMu.Unlock()
}

// RenewalFailures reports how many expiry renewals after a committed part have
// failed, and the most recent failure. A failed renewal does not fail the part.
// Status reports the expiry that is actually stored.
func (b *Blobs) RenewalFailures() (uint64, error) {
	b.renewMu.Lock()
	defer b.renewMu.Unlock()
	return b.renewFailures, b.lastRenewErr
}

// Complete merges every part, re-verifies each chunk and the whole object, and
// only then publishes it. A verification failure consumes the upload so a
// retry starts clean; an I/O failure keeps it for resume.
func (b *Blobs) Complete(ctx context.Context, uploadID string, caller BlobCaller) (CompleteResult, error) {
	if !uploadIDPattern.MatchString(uploadID) {
		return CompleteResult{}, ErrUploadNotFound
	}
	lock := b.uploadLock(uploadID)
	lock.Lock()
	defer lock.Unlock()
	upload, err := b.loadUpload(ctx, uploadID, caller)
	if err != nil {
		return CompleteResult{}, err
	}

	count := partCount(upload.Size, upload.PartSize)
	parts, err := b.store.ListBlobParts(ctx, uploadID)
	if err != nil {
		return CompleteResult{}, err
	}
	stored := make(map[int]BlobPart, len(parts))
	for _, part := range parts {
		stored[part.PartNo] = part
	}
	for n := 1; n <= count; n++ {
		part, ok := stored[n]
		if !ok {
			return CompleteResult{}, fmt.Errorf("%w：缺少第 %d 片", ErrBlobIncomplete, n)
		}
		expected, _ := partSize(upload, n)
		if part.Size != expected {
			return CompleteResult{}, fmt.Errorf("%w：第 %d 片", ErrPartSizeMismatch, n)
		}
		info, err := b.files.Stat(b.partPath(uploadID, n))
		if err != nil || info.Size() != expected {
			return CompleteResult{}, fmt.Errorf("%w：缺少第 %d 片", ErrBlobIncomplete, n)
		}
	}

	// Always merge and rehash the uploaded parts, even when the object already
	// exists. Reusing the object without this check would let any same-scope
	// caller claim a known digest by uploading arbitrary same-size parts.
	shardDir := filepath.Join(b.objectsDir, upload.SHA256[:2])
	if err := b.files.MkdirAll(shardDir, 0o700); err != nil {
		return CompleteResult{}, fmt.Errorf("无法创建内容目录：%w", err)
	}
	tmp, err := b.files.CreateTemp(shardDir, ".tmp-*")
	if err != nil {
		return CompleteResult{}, fmt.Errorf("无法写入内容对象：%w", err)
	}
	tmpName := tmp.Name()
	whole := sha256.New()
	merged := int64(0)
	writeErr := b.mergeParts(upload, stored, count, tmp, whole, &merged)
	if writeErr == nil && merged != upload.Size {
		writeErr = ErrPartSizeMismatch
	}
	if writeErr == nil {
		actual := hex.EncodeToString(whole.Sum(nil))
		if actual != upload.SHA256 {
			writeErr = ErrBlobHashMismatch
		}
	}
	if writeErr == nil {
		writeErr = tmp.Sync()
	}
	if closeErr := tmp.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = b.files.Remove(tmpName)
		if isVerifyFailure(writeErr) {
			b.dropUpload(ctx, uploadID)
		}
		return CompleteResult{}, writeErr
	}

	objectLock := b.objectLock(upload.SHA256)
	objectLock.Lock()
	deduplicated := false
	if info, statErr := b.files.Stat(b.objectPath(upload.SHA256)); statErr == nil {
		if info.Size() != upload.Size {
			objectLock.Unlock()
			_ = b.files.Remove(tmpName)
			return CompleteResult{}, fmt.Errorf("%w：物理对象大小不一致", ErrBlobConflict)
		}
		deduplicated = true
		_ = b.files.Remove(tmpName)
	} else if renameErr := b.files.Replace(tmpName, b.objectPath(upload.SHA256)); renameErr != nil {
		objectLock.Unlock()
		_ = b.files.Remove(tmpName)
		return CompleteResult{}, fmt.Errorf("无法发布内容对象：%w", renameErr)
	}
	objectLock.Unlock()

	result, err := b.finish(ctx, upload, deduplicated)
	if err != nil {
		return CompleteResult{}, err
	}
	_ = b.files.RemoveAll(b.uploadDir(uploadID))
	return result, nil
}

// Abort discards an upload. Unknown or unauthorized ids are a no-op so an
// upload id cannot be probed.
func (b *Blobs) Abort(ctx context.Context, uploadID string, caller BlobCaller) error {
	if !uploadIDPattern.MatchString(uploadID) {
		return nil
	}
	lock := b.uploadLock(uploadID)
	lock.Lock()
	defer lock.Unlock()
	if _, err := b.loadUpload(ctx, uploadID, caller); err != nil {
		if errors.Is(err, ErrUploadNotFound) {
			return nil
		}
		return err
	}
	b.dropUpload(ctx, uploadID)
	return nil
}

// AuthorizedRef returns the first reference the caller may use for sha256, or
// ErrBlobNotFound. A caller without an authorized reference cannot tell whether
// the object exists.
func (b *Blobs) AuthorizedRef(ctx context.Context, sha256 string, caller BlobCaller) (BlobRef, error) {
	sha256 = strings.ToLower(strings.TrimSpace(sha256))
	if !blobHashPattern.MatchString(sha256) {
		return BlobRef{}, ErrBlobNotFound
	}
	refs, err := b.store.ListBlobRefs(ctx, sha256)
	if err != nil {
		return BlobRef{}, err
	}
	for _, ref := range refs {
		if allowsRef(caller, ref) {
			return ref, nil
		}
	}
	return BlobRef{}, ErrBlobNotFound
}

func allowsRef(caller BlobCaller, ref BlobRef) bool {
	return caller.canBlobRef(ref)
}

// OpenObject opens a published object for reading after the caller has been
// authorized. A missing or wrong-sized file is reported as corrupt.
func (b *Blobs) OpenObject(ctx context.Context, sha256 string) (*os.File, BlobObject, error) {
	sha256 = strings.ToLower(strings.TrimSpace(sha256))
	if !blobHashPattern.MatchString(sha256) {
		return nil, BlobObject{}, ErrBlobNotFound
	}
	object, ok, err := b.store.GetBlobObject(ctx, sha256)
	if err != nil {
		return nil, BlobObject{}, err
	}
	if !ok {
		return nil, BlobObject{}, ErrBlobNotFound
	}
	file, err := b.files.Open(b.objectPath(sha256))
	if err != nil {
		return nil, object, ErrBlobCorrupt
	}
	info, err := file.Stat()
	if err != nil || info.Size() != object.Size {
		_ = file.Close()
		return nil, object, ErrBlobCorrupt
	}
	return file, object, nil
}

// VerifyObject re-hashes one object.
func (b *Blobs) VerifyObject(ctx context.Context, sha256 string) (VerifyObject, error) {
	sha256 = strings.ToLower(strings.TrimSpace(sha256))
	if !blobHashPattern.MatchString(sha256) {
		return VerifyObject{}, ErrBlobBadRequest
	}
	object, ok, err := b.store.GetBlobObject(ctx, sha256)
	if err != nil {
		return VerifyObject{}, err
	}
	if !ok {
		return VerifyObject{SHA256: sha256, OK: false, Detail: "对象记录缺失"}, nil
	}
	report := VerifyObject{
		SHA256:       sha256,
		Size:         object.Size,
		ExpectedSize: object.Size,
	}
	actual, err := b.hashFile(b.objectPath(sha256))
	if errors.Is(err, os.ErrNotExist) {
		report.Detail = "对象文件缺失"
		return report, nil
	}
	if err != nil {
		return VerifyObject{}, fmt.Errorf("无法读取内容对象：%w", err)
	}
	report.ActualSize = actual.size
	switch {
	case actual.size != object.Size:
		report.Detail = "对象大小不符"
	case actual.hash != object.SHA256:
		report.Detail = "对象哈希不符"
	default:
		report.OK = true
		_ = b.store.ReverifyBlobObject(ctx, sha256, b.now())
	}
	return report, nil
}

// VerifyAll checks every database reference against the physical object tree.
func (b *Blobs) VerifyAll(ctx context.Context) (VerifyReport, error) {
	objects, err := b.store.ListBlobObjects(ctx)
	if err != nil {
		return VerifyReport{}, err
	}
	refs, err := b.store.ListAllBlobRefs(ctx)
	if err != nil {
		return VerifyReport{}, err
	}
	report := VerifyReport{
		Objects:   len(objects),
		Refs:      len(refs),
		Issues:    []VerifyIssue{},
		CheckedAt: b.now(),
	}
	known := make(map[string]struct{}, len(objects))
	add := func(issue VerifyIssue) {
		if len(report.Issues) >= maxVerifyIssues {
			return
		}
		report.Issues = append(report.Issues, issue)
	}
	for _, object := range objects {
		known[object.SHA256] = struct{}{}
		actual, err := b.hashFile(b.objectPath(object.SHA256))
		switch {
		case errors.Is(err, os.ErrNotExist):
			report.Missing++
			add(VerifyIssue{Kind: "object_missing", SHA256: object.SHA256,
				Path: filepath.Join(object.SHA256[:2], object.SHA256), ExpectedSize: object.Size})
		case err != nil:
			report.Corrupt++
			add(VerifyIssue{Kind: "object_hash_mismatch", SHA256: object.SHA256, Detail: err.Error()})
		case actual.size != object.Size:
			report.Corrupt++
			add(VerifyIssue{Kind: "object_size_mismatch", SHA256: object.SHA256,
				Path:         filepath.Join(object.SHA256[:2], object.SHA256),
				ExpectedSize: object.Size, ActualSize: actual.size})
		case actual.hash != object.SHA256:
			report.Corrupt++
			add(VerifyIssue{Kind: "object_hash_mismatch", SHA256: object.SHA256,
				Path:         filepath.Join(object.SHA256[:2], object.SHA256),
				ExpectedSize: object.Size, ActualSize: actual.size})
		}
	}
	// A reference with no object row is invisible to the loop above: the
	// restore lost the object row but kept the refs, or a future delete path
	// cascaded wrongly. Report it so a session pointing at nothing is not
	// mistaken for a healthy store.
	for _, ref := range refs {
		if _, ok := known[ref.SHA256]; ok {
			continue
		}
		report.BrokenRefs++
		add(VerifyIssue{Kind: "ref_missing_object", SHA256: ref.SHA256,
			Detail: fmt.Sprintf("%s / %s / %s", ref.Project, ref.SessionKey, ref.Kind)})
	}

	entries, err := b.files.ReadDir(b.objectsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return VerifyReport{}, fmt.Errorf("无法读取内容目录：%w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() {
			if strings.HasPrefix(name, ".tmp-") {
				add(VerifyIssue{Kind: "temp_file", Path: name})
			} else {
				add(VerifyIssue{Kind: "unexpected_entry", Path: name})
			}
			continue
		}
		if len(name) != 2 || !isHex(name) {
			add(VerifyIssue{Kind: "unexpected_entry", Path: name})
			continue
		}
		files, readErr := b.files.ReadDir(filepath.Join(b.objectsDir, name))
		if readErr != nil {
			return VerifyReport{}, fmt.Errorf("无法读取内容目录：%w", readErr)
		}
		for _, file := range files {
			rel := filepath.Join(name, file.Name())
			if file.IsDir() {
				add(VerifyIssue{Kind: "unexpected_entry", Path: rel})
				continue
			}
			if strings.HasPrefix(file.Name(), ".tmp-") {
				add(VerifyIssue{Kind: "temp_file", Path: rel})
				continue
			}
			if !blobHashPattern.MatchString(file.Name()) {
				report.Orphans++
				add(VerifyIssue{Kind: "object_unreferenced", Path: rel})
				continue
			}
			if _, ok := known[file.Name()]; !ok {
				report.Orphans++
				add(VerifyIssue{Kind: "object_unreferenced", Path: rel})
				continue
			}
			if file.Name()[:2] != name {
				add(VerifyIssue{Kind: "unexpected_entry", Path: rel, SHA256: file.Name()})
			}
		}
	}
	report.OK = report.Missing == 0 && report.Corrupt == 0 && report.BrokenRefs == 0
	return report, nil
}

// CleanupExpired removes expired upload rows and their staging directories. The
// row is deleted first, which releases its declared quota. A row renewed after
// it was listed is kept. A staging directory that cannot be removed is reported
// in the returned error. Its quota is already released, but its bytes stay on
// disk until a later pass or an operator removes them.
func (b *Blobs) CleanupExpired(ctx context.Context) (int, error) {
	now := b.now()
	ids, err := b.store.ExpiredBlobUploads(ctx, now)
	if err != nil {
		return 0, err
	}
	removed := 0
	var removeErr error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return removed, joinCleanupErr(removeErr, err)
		}
		lock := b.uploadLock(id)
		lock.Lock()
		deleted, err := b.store.DeleteExpiredBlobUpload(ctx, id, now)
		if err != nil {
			lock.Unlock()
			return removed, joinCleanupErr(removeErr, err)
		}
		if deleted {
			removed++
			if rmErr := b.files.RemoveAll(b.uploadDir(id)); rmErr != nil {
				removeErr = joinCleanupErr(removeErr, fmt.Errorf("无法删除上传暂存目录：%w", rmErr))
			}
		}
		lock.Unlock()
	}
	return removed, removeErr
}

// joinCleanupErr combines two cleanup errors without dropping either. A lone
// error is returned unchanged, so a pure context cancellation still compares
// equal to context.Canceled.
func joinCleanupErr(a, b error) error {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return errors.Join(a, b)
}

func (b *Blobs) maybeCleanup(ctx context.Context) {
	now := b.now()
	b.cleanupMu.Lock()
	if !b.lastCleanup.IsZero() && now.Sub(b.lastCleanup) < cleanupInterval {
		b.cleanupMu.Unlock()
		return
	}
	b.lastCleanup = now
	b.cleanupMu.Unlock()
	_, _ = b.CleanupExpired(ctx)
}

func (b *Blobs) mergeParts(upload BlobUpload, stored map[int]BlobPart, count int, dst io.Writer, whole io.Writer, merged *int64) error {
	buf := make([]byte, 128<<10)
	for n := 1; n <= count; n++ {
		part, err := b.files.Open(b.partPath(upload.UploadID, n))
		if err != nil {
			return fmt.Errorf("%w：缺少第 %d 片", ErrBlobIncomplete, n)
		}
		partHasher := sha256.New()
		written, copyErr := io.CopyBuffer(io.MultiWriter(dst, whole, partHasher), part, buf)
		closeErr := part.Close()
		if copyErr != nil {
			return fmt.Errorf("无法读取分片：%w", copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("无法读取分片：%w", closeErr)
		}
		expected, _ := partSize(upload, n)
		if written != expected {
			return fmt.Errorf("%w：第 %d 片", ErrPartSizeMismatch, n)
		}
		if hex.EncodeToString(partHasher.Sum(nil)) != stored[n].SHA256 {
			return fmt.Errorf("%w：第 %d 片", ErrPartHashMismatch, n)
		}
		*merged += written
	}
	return nil
}

func (b *Blobs) finish(ctx context.Context, upload BlobUpload, deduplicated bool) (CompleteResult, error) {
	now := b.now()
	owner := upload.OwnerDeviceID
	ref := BlobRef{
		SHA256:        upload.SHA256,
		RepoKey:       upload.RepoKey,
		Project:       upload.Project,
		SessionKey:    upload.SessionKey,
		OwnerDeviceID: owner,
		Kind:          upload.Kind,
		CreatedAt:     now,
	}
	object := BlobObject{
		SHA256:    upload.SHA256,
		Size:      upload.Size,
		CreatedAt: now,
	}
	created, err := b.store.FinishBlobUpload(ctx, upload.UploadID, object, ref, now)
	if err != nil {
		return CompleteResult{}, err
	}
	object.VerifiedAt = &now
	return CompleteResult{
		Object:       object,
		Ref:          ref,
		Deduplicated: deduplicated || !created,
	}, nil
}

func (b *Blobs) loadUpload(ctx context.Context, uploadID string, caller BlobCaller) (BlobUpload, error) {
	upload, ok, err := b.store.GetBlobUpload(ctx, uploadID)
	if err != nil {
		return BlobUpload{}, err
	}
	if !ok {
		return BlobUpload{}, ErrUploadNotFound
	}
	if !caller.canBlobRef(BlobRef{
		RepoKey:       upload.RepoKey,
		Project:       upload.Project,
		SessionKey:    upload.SessionKey,
		OwnerDeviceID: upload.OwnerDeviceID,
	}) {
		return BlobUpload{}, ErrUploadNotFound
	}
	now := b.now()
	// An upload past its absolute deadline stays unusable even if a policy
	// change left its stored expiry in the future.
	if !upload.ExpiresAt.After(now) || !now.Before(b.policy.AbsoluteDeadline(upload.CreatedAt)) {
		b.dropUpload(ctx, uploadID)
		return BlobUpload{}, ErrUploadNotFound
	}
	return upload, nil
}

func (b *Blobs) state(ctx context.Context, upload BlobUpload) (UploadState, error) {
	parts, err := b.store.ListBlobParts(ctx, upload.UploadID)
	if err != nil {
		return UploadState{}, err
	}
	uploaded := make([]int, 0, len(parts))
	for _, part := range parts {
		info, err := b.files.Stat(b.partPath(upload.UploadID, part.PartNo))
		if err == nil && info.Size() == part.Size {
			uploaded = append(uploaded, part.PartNo)
		}
	}
	return UploadState{
		UploadID:      upload.UploadID,
		SHA256:        upload.SHA256,
		Size:          upload.Size,
		PartSize:      upload.PartSize,
		PartCount:     partCount(upload.Size, upload.PartSize),
		UploadedParts: uploaded,
		CreatedAt:     upload.CreatedAt,
		ExpiresAt:     upload.ExpiresAt,
	}, nil
}

func (b *Blobs) dropUpload(ctx context.Context, uploadID string) {
	_ = b.store.DeleteBlobUpload(ctx, uploadID)
	_ = b.files.RemoveAll(b.uploadDir(uploadID))
}

func (b *Blobs) objectPath(sha256 string) string {
	return filepath.Join(b.objectsDir, sha256[:2], sha256)
}

func (b *Blobs) uploadDir(uploadID string) string {
	return filepath.Join(b.uploadsDir, uploadID)
}

func (b *Blobs) partPath(uploadID string, partNo int) string {
	return filepath.Join(b.uploadDir(uploadID), fmt.Sprintf("%d.part", partNo))
}

func (b *Blobs) uploadLock(key string) *sync.Mutex {
	return &b.uploadLocks[lockIndex(key)]
}

func (b *Blobs) objectLock(key string) *sync.Mutex {
	return &b.objectLocks[lockIndex(key)]
}

func lockIndex(key string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h & 255)
}

func normalizeSpec(spec BlobSpec) (BlobSpec, error) {
	spec.SHA256 = strings.ToLower(strings.TrimSpace(spec.SHA256))
	if !blobHashPattern.MatchString(spec.SHA256) {
		return BlobSpec{}, fmt.Errorf("%w：sha256 必须是 64 位小写十六进制", ErrBlobBadRequest)
	}
	if spec.Size < 0 || spec.Size > MaxObjectSize {
		return BlobSpec{}, ErrBlobTooLarge
	}
	if spec.PartSize == 0 {
		spec.PartSize = DefaultPartSize
	}
	if spec.PartSize < 1 || spec.PartSize > MaxPartSize {
		return BlobSpec{}, fmt.Errorf("%w：分片大小超出范围", ErrBlobTooLarge)
	}
	if partCount(spec.Size, spec.PartSize) > MaxParts {
		return BlobSpec{}, fmt.Errorf("%w：分片数量超出范围", ErrBlobTooLarge)
	}
	spec.Kind = strings.TrimSpace(spec.Kind)
	if spec.Kind == "" {
		spec.Kind = "generic"
	}
	if !blobKindPattern.MatchString(spec.Kind) {
		return BlobSpec{}, fmt.Errorf("%w：kind 格式无效", ErrBlobBadRequest)
	}
	spec.Project = strings.TrimSpace(spec.Project)
	if spec.Project == "" || len(spec.Project) > 1024 {
		return BlobSpec{}, fmt.Errorf("%w：缺少仓库", ErrBlobBadRequest)
	}
	spec.SessionKey = strings.TrimSpace(spec.SessionKey)
	if len(spec.SessionKey) > 512 {
		return BlobSpec{}, fmt.Errorf("%w：会话标识过长", ErrBlobBadRequest)
	}
	return spec, nil
}

func partCount(size, partSize int64) int {
	if size == 0 {
		return 0
	}
	return int((size + partSize - 1) / partSize)
}

func partSize(upload BlobUpload, partNo int) (int64, bool) {
	count := partCount(upload.Size, upload.PartSize)
	if partNo < 1 || partNo > count {
		return 0, false
	}
	start := int64(partNo-1) * upload.PartSize
	size := upload.PartSize
	if partNo == count {
		size = upload.Size - start
	}
	return size, true
}

func isVerifyFailure(err error) bool {
	return errors.Is(err, ErrPartHashMismatch) ||
		errors.Is(err, ErrPartSizeMismatch) ||
		errors.Is(err, ErrBlobHashMismatch) ||
		errors.Is(err, ErrBlobIncomplete)
}

type fileDigest struct {
	size int64
	hash string
}

func (b *Blobs) hashFile(path string) (fileDigest, error) {
	file, err := b.files.Open(path)
	if err != nil {
		return fileDigest{}, err
	}
	defer file.Close()
	hasher := sha256.New()
	size, err := io.Copy(hasher, file)
	if err != nil {
		return fileDigest{}, err
	}
	return fileDigest{size: size, hash: hex.EncodeToString(hasher.Sum(nil))}, nil
}

func isHex(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return value != ""
}
