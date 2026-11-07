package content

import (
	"errors"
	"fmt"
	"time"
)

// Defaults for pending resumable uploads. The idle and absolute TTLs bound how
// long an upload can be resumed. The quotas bound the declared sizes and counts
// of pending uploads. They are accounting limits, not a measure of disk usage.
const (
	DefaultUploadIdleTTL           = 24 * time.Hour
	DefaultUploadAbsoluteTTL       = 7 * 24 * time.Hour
	DefaultDeviceMaxBytes    int64 = 16 << 30
	DefaultDeviceMaxUploads        = 32
	DefaultGlobalMaxBytes    int64 = 64 << 30

	// UploadTTL is the default idle TTL. It is kept for callers that predate UploadPolicy.
	UploadTTL = DefaultUploadIdleTTL
)

// Quota scopes reported by BlobQuotaError.Scope.
const (
	QuotaScopeDeviceUploads = "device_uploads"
	QuotaScopeDeviceBytes   = "device_bytes"
	QuotaScopeGlobalBytes   = "global_bytes"
)

// ErrUploadPolicyInvalid means a configured upload policy cannot be used.
var ErrUploadPolicyInvalid = errors.New("上传保留策略无效")

// ErrBlobQuotaExceeded means admitting a new upload would exceed a declared-size
// or count quota. It is not a disk-space error. Resuming an existing upload
// never reports it.
var ErrBlobQuotaExceeded = errors.New("上传配额已满")

// BlobQuotaError names the quota scope that rejected an admission. It matches
// ErrBlobQuotaExceeded with errors.Is.
type BlobQuotaError struct {
	Scope     string
	Limit     int64
	InUse     int64
	Requested int64
}

func (e *BlobQuotaError) Error() string {
	return fmt.Sprintf("%s（%s：已占用 %d，本次 %d，上限 %d）",
		ErrBlobQuotaExceeded, e.Scope, e.InUse, e.Requested, e.Limit)
}

// Is makes errors.Is(err, ErrBlobQuotaExceeded) true for a quota rejection.
func (e *BlobQuotaError) Is(target error) bool {
	return target == ErrBlobQuotaExceeded
}

// UploadPolicy bounds pending resumable uploads. Quotas count the declared sizes
// of unexpired upload rows, so they do not measure physical disk use.
type UploadPolicy struct {
	// IdleTTL is how long an upload stays resumable after its last successful
	// admission or committed part.
	IdleTTL time.Duration
	// AbsoluteTTL is the hard limit measured from creation. An upload past it is
	// never renewed.
	AbsoluteTTL time.Duration
	// DeviceMaxBytes caps the summed declared size of one owner device's pending uploads.
	DeviceMaxBytes int64
	// DeviceMaxUploads caps how many pending uploads one owner device may hold.
	DeviceMaxUploads int
	// GlobalMaxBytes caps the summed declared size of all pending uploads. Zero
	// disables this cap.
	GlobalMaxBytes int64
}

// DefaultUploadPolicy returns the built-in policy.
func DefaultUploadPolicy() UploadPolicy {
	return UploadPolicy{
		IdleTTL:          DefaultUploadIdleTTL,
		AbsoluteTTL:      DefaultUploadAbsoluteTTL,
		DeviceMaxBytes:   DefaultDeviceMaxBytes,
		DeviceMaxUploads: DefaultDeviceMaxUploads,
		GlobalMaxBytes:   DefaultGlobalMaxBytes,
	}
}

// Validate rejects a policy the blob service cannot enforce. Only GlobalMaxBytes
// accepts zero, which disables the global cap. Negative values are invalid.
func (p UploadPolicy) Validate() error {
	switch {
	case p.IdleTTL <= 0:
		return fmt.Errorf("%w：闲置过期时间必须大于 0", ErrUploadPolicyInvalid)
	case p.AbsoluteTTL <= 0:
		return fmt.Errorf("%w：绝对过期时间必须大于 0", ErrUploadPolicyInvalid)
	case p.DeviceMaxBytes <= 0:
		return fmt.Errorf("%w：单设备字节上限必须大于 0", ErrUploadPolicyInvalid)
	case p.DeviceMaxUploads <= 0:
		return fmt.Errorf("%w：单设备上传数上限必须大于 0", ErrUploadPolicyInvalid)
	case p.GlobalMaxBytes < 0:
		return fmt.Errorf("%w：全局字节上限不能为负数（0 表示不限制）", ErrUploadPolicyInvalid)
	}
	return nil
}

// AbsoluteDeadline is the instant after which an upload created at created can
// never be resumed.
func (p UploadPolicy) AbsoluteDeadline(created time.Time) time.Time {
	return created.Add(p.AbsoluteTTL)
}

// InitialExpiry returns the expiry of an upload created at now:
// min(now+IdleTTL, created+AbsoluteTTL).
func (p UploadPolicy) InitialExpiry(now time.Time) time.Time {
	return minTime(now.Add(p.IdleTTL), p.AbsoluteDeadline(now))
}

// RenewedExpiry returns the expiry after an authorized resume or a committed
// part. It is max(current, now+IdleTTL), capped at the absolute deadline. A
// renewal never shortens current, and it never extends past the absolute
// deadline. If the absolute deadline has already passed, the result is not
// after now, so the upload stays expired.
func (p UploadPolicy) RenewedExpiry(created, current, now time.Time) time.Time {
	next := now.Add(p.IdleTTL)
	if current.After(next) {
		next = current
	}
	return minTime(next, p.AbsoluteDeadline(created))
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
