package hubclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Stepped uploads.
//
// UploadStep moves one upload forward by at most one HTTP request: the init, a
// single missing part, or the completion. It never retries internally. The
// caller owns durability. It persists the cursor returned by each successful
// call before it makes the next call.
//
// Error contract: the returned cursor is always the one the caller should
// persist. On any error it equals the input cursor, so an error never implies
// that a request was acknowledged. Two exceptions exist. A zero input cursor is
// returned bound to the digest, size and meta of this call. ErrBlobUploadStale
// returns a reset cursor whose phase is init; the next call sends a new init.
//
// File contract: the local file is frozen and immutable from the first step
// until the upload is done. The init step hashes the whole file once, before
// the init request leaves, unless the client carries a FrozenBlobProof for this
// file (see frozen_blob.go). Later steps check only that the file is a regular
// file of the expected size. They do not rehash it. A file that changes after
// init is caught by the Hub, which hashes the merged object at completion, and
// by the next init, which hashes the file again.

const (
	blobCursorVersion = 1

	blobPhaseInit  = "init"
	blobPhaseParts = "parts"
	blobPhaseDone  = "done"

	// The Hub's limits, mirrored from internal/content. hubclient does not import
	// that package, so tests pin these values.
	blobHubMaxObjectBytes int64 = 8 << 30
	blobHubMaxPartBytes   int64 = 64 << 20
	blobHubMaxParts             = 10000

	blobMaxInitResponseBytes = 1 << 20
	blobMaxAckResponseBytes  = 64 << 10
)

// Kinds reported by BlobClient.NextStepRequest, naming the next UploadStep call.
const (
	BlobStepInit     = "init"
	BlobStepPart     = "part"
	BlobStepComplete = "complete"
	BlobStepReset    = "reset"
	BlobStepDone     = "done"
)

var (
	// ErrBlobUploadStale means the Hub no longer holds the upload the cursor
	// named, or the cursor had expired locally. The returned cursor is reset.
	// Persist it and call UploadStep again. This is not a failure of the object.
	ErrBlobUploadStale = errors.New("上传任务已被服务端丢弃或已过期，游标已重置，下一步将重新创建上传")
	// ErrBlobCursorInvalid means the cursor is corrupt or was written by an
	// unsupported format. No request is sent.
	ErrBlobCursorInvalid = errors.New("上传游标无效")
	// ErrBlobCursorMismatch means the cursor belongs to another digest, size or
	// metadata binding. No request is sent.
	ErrBlobCursorMismatch = errors.New("上传游标与对象哈希、大小或元数据不一致")
	// ErrBlobFileMismatch means the local file is not the frozen object: its size
	// or its whole-file hash differs from the request.
	ErrBlobFileMismatch = errors.New("本地文件与期望的哈希或大小不一致")
	// ErrBlobResponseInvalid means the Hub answered with a body that does not
	// match the request. The cursor is not advanced.
	ErrBlobResponseInvalid = errors.New("上传服务端响应无效")

	blobUploadIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// BlobUploadCursor is the durable position of one stepped upload. It is plain
// JSON: persist the whole struct. A zero value starts a new upload.
//
// Compatibility: Version is 1. Decoders ignore unknown JSON fields, so future
// writers may add fields. A cursor with another version is rejected, not
// guessed at.
type BlobUploadCursor struct {
	Version int `json:"version"`
	// Phase is "init" before the upload exists, "parts" while it is open, and
	// "done" once the object is published.
	Phase string `json:"phase"`

	// SHA256 and Size bind the cursor to one frozen object.
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// Project, SessionKey and Kind bind the cursor to the BlobMeta identity.
	Project    string `json:"project"`
	SessionKey string `json:"sessionKey"`
	Kind       string `json:"kind"`
	// PartSizeHint is the BlobMeta.PartSize that the init request carried. The
	// Hub's PartSize, once returned, governs the upload. A changed hint does not
	// invalidate an existing cursor.
	PartSizeHint int64 `json:"partSizeHint"`
	// InitBytes is the exact init JSON size sent. OnUploadPlan receives it.
	InitBytes int64 `json:"initBytes"`

	// UploadID, PartSize and PartCount come from the Hub's init response. The
	// client never changes them. UploadedParts grows only after a part is
	// acknowledged, and it stays sorted and unique.
	UploadID      string    `json:"uploadId,omitempty"`
	PartSize      int64     `json:"partSize"`
	PartCount     int       `json:"partCount"`
	UploadedParts []int     `json:"uploadedParts,omitempty"`
	CreatedAt     time.Time `json:"createdAt,omitzero"`
	// ExpiresAt is the Hub's expiry. At or after it, the client resets locally
	// without sending a request.
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

// Done reports whether the upload is published. A done cursor needs no request.
func (c BlobUploadCursor) Done() bool { return c.Phase == blobPhaseDone }

// BlobStepPreview describes the next UploadStep call without network I/O.
// BodyBytes is the exact request body size that call will charge and send.
// Parts are never read, so the preview has no file dependency.
type BlobStepPreview struct {
	// Kind is one of the BlobStep constants.
	Kind string
	// PartNo is the part the next call sends. It is set only for BlobStepPart.
	PartNo int
	// BodyBytes is the exact body size of the next request. It is zero for
	// reset and done.
	BodyBytes int64
	// InitBytes is the init body size of this upload. It is the value that
	// OnUploadPlan receives. It is set for every kind except reset.
	InitBytes int64
	// MaxUnsentPartBytes is the value OnUploadPlan receives with the next part.
	MaxUnsentPartBytes int64
}

// UploadStep advances one upload by at most one HTTP request and returns the
// cursor to persist. done is true once the object is published or was already
// present. The call never retries internally: a failed request leaves the
// cursor unchanged, and the caller decides when to call again.
//
// The request body is charged through OnSend before it is sent, with the exact
// byte count. A refused charge stops the call before any request. OnUploadPlan
// runs before every part PUT, with the cursor's actual state. The plan hook
// does not see the file or the part bytes.
//
// expectedDigest and expectedSize name the frozen object. meta is the identity
// of the upload. The cursor must carry the same binding on every call.
func (c *BlobClient) UploadStep(ctx context.Context, path, expectedDigest string, expectedSize int64, meta BlobMeta, cursor BlobUploadCursor) (BlobUploadCursor, bool, error) {
	if err := ctx.Err(); err != nil {
		return cursor, false, err
	}
	bound, err := bindBlobStepCursor(expectedDigest, expectedSize, meta, cursor)
	if err != nil {
		return bound, false, err
	}
	switch bound.Phase {
	case blobPhaseDone:
		return bound, true, nil
	case blobPhaseInit:
		return c.stepInit(ctx, path, bound, meta)
	default:
		return c.stepParts(ctx, path, bound)
	}
}

// NextStepRequest reports the next UploadStep request without touching the
// network or the file. A scheduler can use BodyBytes to reserve budget before
// it calls UploadStep. The result matches the next call exactly, except for
// the Hub's own refusals.
func (c *BlobClient) NextStepRequest(expectedDigest string, expectedSize int64, meta BlobMeta, cursor BlobUploadCursor) (BlobStepPreview, error) {
	cur, err := bindBlobStepCursor(expectedDigest, expectedSize, meta, cursor)
	if err != nil {
		return BlobStepPreview{}, err
	}
	switch cur.Phase {
	case blobPhaseDone:
		return BlobStepPreview{Kind: BlobStepDone}, nil
	case blobPhaseInit:
		body, err := blobInitBody(cur.SHA256, cur.Size, meta)
		if err != nil {
			return BlobStepPreview{}, err
		}
		return BlobStepPreview{Kind: BlobStepInit, BodyBytes: int64(len(body)), InitBytes: int64(len(body))}, nil
	}
	if blobCursorExpired(cur, time.Now()) {
		return BlobStepPreview{Kind: BlobStepReset}, nil
	}
	maxUnsent, err := maxUnsentBlobPart(cur.uploadState())
	if err != nil {
		return BlobStepPreview{}, err
	}
	preview := BlobStepPreview{InitBytes: cur.InitBytes, MaxUnsentPartBytes: maxUnsent}
	n := nextMissingBlobPart(cur)
	if n == 0 {
		preview.Kind = BlobStepComplete
		preview.BodyBytes = int64(len("{}"))
		return preview, nil
	}
	preview.Kind = BlobStepPart
	preview.PartNo = n
	preview.BodyBytes = blobPartBytes(cur, n)
	return preview, nil
}

func (c *BlobClient) stepInit(ctx context.Context, path string, cur BlobUploadCursor, meta BlobMeta) (BlobUploadCursor, bool, error) {
	if err := c.checkInitFile(ctx, path, cur.SHA256, cur.Size); err != nil {
		return cur, false, err
	}
	body, err := blobInitBody(cur.SHA256, cur.Size, meta)
	if err != nil {
		return cur, false, err
	}
	req, err := c.request(ctx, http.MethodPost, "/api/hub/blob-uploads", bytes.NewReader(body))
	if err != nil {
		return cur, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := c.charge(int64(len(body))); err != nil {
		return cur, false, err
	}
	res, err := c.do(req)
	if err != nil {
		return cur, false, err
	}
	defer closeBlobBody(res)
	if err := blobStatus("创建上传任务", res); err != nil {
		return cur, false, err
	}
	var state blobUploadState
	if err := json.NewDecoder(io.LimitReader(res.Body, blobMaxInitResponseBytes)).Decode(&state); err != nil {
		return cur, false, fmt.Errorf("%w：%v", ErrBlobResponseInvalid, err)
	}
	next, done, err := adoptBlobInitState(cur, meta, int64(len(body)), state)
	if err != nil {
		return cur, false, err
	}
	return next, done, nil
}

// stepParts sends one missing part, or the completion when no part is missing.
func (c *BlobClient) stepParts(ctx context.Context, path string, cur BlobUploadCursor) (BlobUploadCursor, bool, error) {
	if blobCursorExpired(cur, time.Now()) {
		return resetBlobCursor(cur), false, fmt.Errorf("%w：本地记录的上传期限已到", ErrBlobUploadStale)
	}
	n := nextMissingBlobPart(cur)
	if n == 0 {
		return c.stepComplete(ctx, cur)
	}
	return c.stepPart(ctx, path, cur, n)
}

func (c *BlobClient) stepPart(ctx context.Context, path string, cur BlobUploadCursor, n int) (BlobUploadCursor, bool, error) {
	file, err := openBlobStepFile(path, cur.Size)
	if err != nil {
		return cur, false, err
	}
	defer file.Close()
	// Refuse before any part byte is read, using the Hub's actual state.
	maxUnsent, err := maxUnsentBlobPart(cur.uploadState())
	if err != nil {
		return cur, false, err
	}
	if c.OnUploadPlan != nil {
		if err := c.OnUploadPlan(cur.InitBytes, maxUnsent); err != nil {
			return cur, false, err
		}
	}
	start := int64(n-1) * cur.PartSize
	chunk := make([]byte, blobPartBytes(cur, n))
	if _, err := io.ReadFull(io.NewSectionReader(file, start, int64(len(chunk))), chunk); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return cur, false, fmt.Errorf("文件在第 %d 片处意外结束", n)
		}
		return cur, false, err
	}
	return c.putStepPart(ctx, cur, n, chunk)
}

func (c *BlobClient) putStepPart(ctx context.Context, cur BlobUploadCursor, n int, chunk []byte) (BlobUploadCursor, bool, error) {
	sum := sha256.Sum256(chunk)
	digest := hex.EncodeToString(sum[:])
	action := fmt.Sprintf("上传第 %d 片", n)
	req, err := c.request(ctx, http.MethodPut, fmt.Sprintf("/api/hub/blob-uploads/%s/parts/%d", cur.UploadID, n), bytes.NewReader(chunk))
	if err != nil {
		return cur, false, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Part-SHA256", digest)
	if err := c.charge(int64(len(chunk))); err != nil {
		return cur, false, err
	}
	res, err := c.do(req)
	if err != nil {
		return cur, false, err
	}
	defer closeBlobBody(res)
	if proofOfUploadAbsence(res) {
		return resetBlobCursor(cur), false, staleBlobError(action, res)
	}
	if err := blobStatus(action, res); err != nil {
		return cur, false, err
	}
	var ack struct {
		PartNo    int       `json:"partNo"`
		SHA256    string    `json:"sha256"`
		Size      int64     `json:"size"`
		ExpiresAt time.Time `json:"expiresAt,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, blobMaxAckResponseBytes)).Decode(&ack); err != nil {
		return cur, false, fmt.Errorf("%w：分片确认无效：%v", ErrBlobResponseInvalid, err)
	}
	if ack.PartNo != n || ack.SHA256 != digest || ack.Size != int64(len(chunk)) {
		return cur, false, fmt.Errorf("%w：分片确认与本地分片不一致", ErrBlobResponseInvalid)
	}
	if !ack.ExpiresAt.IsZero() && !cur.CreatedAt.IsZero() && !ack.ExpiresAt.After(cur.CreatedAt) {
		return cur, false, fmt.Errorf("%w: invalid renewed expiry", ErrBlobResponseInvalid)
	}
	next := cur
	next.UploadedParts = insertBlobPart(cur.UploadedParts, n)
	if !ack.ExpiresAt.IsZero() {
		next.ExpiresAt = ack.ExpiresAt.UTC()
	}
	return next, false, nil
}

func (c *BlobClient) stepComplete(ctx context.Context, cur BlobUploadCursor) (BlobUploadCursor, bool, error) {
	req, err := c.request(ctx, http.MethodPost, "/api/hub/blob-uploads/"+cur.UploadID+"/complete", strings.NewReader("{}"))
	if err != nil {
		return cur, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := c.charge(int64(len("{}"))); err != nil {
		return cur, false, err
	}
	res, err := c.do(req)
	if err != nil {
		return cur, false, err
	}
	defer closeBlobBody(res)
	// Only proven absence resets the cursor. A 400, 409 or 422 at completion is a
	// protocol or checksum conflict. It keeps the cursor and the error for
	// diagnosis, and it never implies that the Hub discarded a valid upload.
	if proofOfUploadAbsence(res) {
		return resetBlobCursor(cur), false, staleBlobError("完成上传", res)
	}
	if err := blobStatus("完成上传", res); err != nil {
		return cur, false, err
	}
	var ack struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, blobMaxAckResponseBytes)).Decode(&ack); err != nil {
		return cur, false, fmt.Errorf("%w：完成上传响应无效：%v", ErrBlobResponseInvalid, err)
	}
	if ack.SHA256 != cur.SHA256 || ack.Size != cur.Size {
		return cur, false, fmt.Errorf("%w：完成上传返回的哈希或大小与本地不一致", ErrBlobResponseInvalid)
	}
	next := cur
	next.Phase = blobPhaseDone
	return next, true, nil
}

func (c *BlobClient) charge(n int64) error {
	if c.OnSend == nil {
		return nil
	}
	return c.OnSend(n)
}

// bindBlobStepCursor checks the caller's digest, size and identity against
// the cursor. A zero cursor is bound to this call and returned as an init
// cursor. Corrupt or mismatched cursors are rejected before any request.
func bindBlobStepCursor(expectedDigest string, expectedSize int64, meta BlobMeta, cursor BlobUploadCursor) (BlobUploadCursor, error) {
	digest := normalizeDigest(expectedDigest)
	if !validDigest(digest) {
		return cursor, fmt.Errorf("%w：无效的内容哈希", ErrBlobCursorInvalid)
	}
	if expectedSize < 0 || expectedSize > blobHubMaxObjectBytes {
		return cursor, fmt.Errorf("%w：对象大小超出上限", ErrBlobCursorInvalid)
	}
	if meta.PartSize < 0 || meta.PartSize > blobHubMaxPartBytes {
		return cursor, fmt.Errorf("%w：分片大小提示超出范围", ErrBlobCursorInvalid)
	}
	if cursor.isZero() {
		return BlobUploadCursor{
			Version:      blobCursorVersion,
			Phase:        blobPhaseInit,
			SHA256:       digest,
			Size:         expectedSize,
			Project:      meta.Project,
			SessionKey:   meta.SessionKey,
			Kind:         meta.Kind,
			PartSizeHint: meta.PartSize,
		}, nil
	}
	if err := validateBlobCursor(cursor); err != nil {
		return cursor, err
	}
	if cursor.SHA256 != digest || cursor.Size != expectedSize ||
		cursor.Project != meta.Project || cursor.SessionKey != meta.SessionKey || cursor.Kind != meta.Kind {
		return cursor, ErrBlobCursorMismatch
	}
	return cursor, nil
}

// validateBlobCursor rejects a cursor whose fields contradict one another or
// the Hub's limits. It never trusts a count or an index that it has not derived.
func validateBlobCursor(cur BlobUploadCursor) error {
	invalid := func(detail string) error {
		return fmt.Errorf("%w：%s", ErrBlobCursorInvalid, detail)
	}
	if cur.Version != blobCursorVersion {
		return invalid("格式版本不受支持")
	}
	if !validDigest(cur.SHA256) {
		return invalid("哈希无效")
	}
	if cur.Size < 0 || cur.Size > blobHubMaxObjectBytes {
		return invalid("对象大小超出范围")
	}
	if cur.PartSizeHint < 0 || cur.PartSizeHint > blobHubMaxPartBytes || cur.InitBytes < 0 {
		return invalid("请求参数超出范围")
	}
	switch cur.Phase {
	case blobPhaseInit:
		if cur.UploadID != "" || cur.PartSize != 0 || cur.PartCount != 0 || len(cur.UploadedParts) != 0 || cur.InitBytes != 0 {
			return invalid("初始化阶段不应包含上传状态")
		}
		return nil
	case blobPhaseDone:
		if cur.InitBytes <= 0 {
			return invalid("完成游标缺少初始化记录")
		}
		return nil
	case blobPhaseParts:
	default:
		return invalid("未知阶段")
	}
	if cur.InitBytes <= 0 {
		return invalid("缺少初始化请求大小")
	}
	if !blobUploadIDPattern.MatchString(cur.UploadID) {
		return invalid("上传标识无效")
	}
	if cur.PartSize < 1 || cur.PartSize > blobHubMaxPartBytes {
		return invalid("分片大小超出范围")
	}
	count, ok := blobPartCount(cur.Size, cur.PartSize)
	if !ok || cur.PartCount != count {
		return invalid("分片数与对象大小不一致")
	}
	prev := 0
	for _, n := range cur.UploadedParts {
		if n <= prev || n > count {
			return invalid("已存分片编号无效或未排序")
		}
		prev = n
	}
	if !cur.CreatedAt.IsZero() && !cur.ExpiresAt.IsZero() && cur.ExpiresAt.Before(cur.CreatedAt) {
		return invalid("过期时间早于创建时间")
	}
	return nil
}

// adoptBlobInitState turns the Hub's init answer into the next cursor. It checks
// that the Hub speaks for the same object and that its part layout is one the
// Hub can produce. The Hub's PartSize is used as is, never shrunk or grown.
func adoptBlobInitState(cur BlobUploadCursor, meta BlobMeta, initBytes int64, state blobUploadState) (BlobUploadCursor, bool, error) {
	if state.SHA256 != cur.SHA256 || state.Size != cur.Size {
		return cur, false, fmt.Errorf("%w：上传任务的哈希或大小与请求不一致", ErrBlobResponseInvalid)
	}
	next := cur
	next.InitBytes = initBytes
	next.PartSizeHint = meta.PartSize
	if state.Deduplicated {
		next.Phase = blobPhaseDone
		return next, true, nil
	}
	if !blobUploadIDPattern.MatchString(state.UploadID) {
		return cur, false, fmt.Errorf("%w：上传标识无效", ErrBlobResponseInvalid)
	}
	if state.PartSize < 1 || state.PartSize > blobHubMaxPartBytes {
		return cur, false, fmt.Errorf("%w：分片大小超出范围", ErrBlobResponseInvalid)
	}
	count, ok := blobPartCount(state.Size, state.PartSize)
	if !ok || state.PartCount != count {
		return cur, false, fmt.Errorf("%w：分片数与对象大小不一致", ErrBlobResponseInvalid)
	}
	parts, err := serverUploadedParts(state.UploadedParts, count)
	if err != nil {
		return cur, false, err
	}
	next.Phase = blobPhaseParts
	next.UploadID = state.UploadID
	next.PartSize = state.PartSize
	next.PartCount = count
	next.UploadedParts = parts
	next.CreatedAt = state.CreatedAt
	next.ExpiresAt = state.ExpiresAt
	return next, false, nil
}

// serverUploadedParts accepts the Hub's list in any order and drops duplicates.
// Every number must name a part that exists.
func serverUploadedParts(parts []int, count int) ([]int, error) {
	out := slices.Clone(parts)
	for _, n := range out {
		if n < 1 || n > count {
			return nil, fmt.Errorf("%w：已存分片编号 %d 超出范围", ErrBlobResponseInvalid, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// blobPartCount returns ceil(size/partSize) with the Hub's bounds applied, and
// reports false when the layout is outside those bounds. It runs before any
// allocation, so a hostile partSize cannot force a large buffer.
func blobPartCount(size, partSize int64) (int, bool) {
	if size < 0 || size > blobHubMaxObjectBytes || partSize < 1 || partSize > blobHubMaxPartBytes {
		return 0, false
	}
	if size == 0 {
		return 0, true
	}
	count := (size-1)/partSize + 1
	if count > blobHubMaxParts {
		return 0, false
	}
	return int(count), true
}

// blobPartBytes is the size of part n: PartSize for every part except the last.
// The cursor must be valid, so n is within 1..PartCount.
func blobPartBytes(cur BlobUploadCursor, n int) int64 {
	start := int64(n-1) * cur.PartSize
	return min(cur.PartSize, cur.Size-start)
}

// nextMissingBlobPart returns the lowest part number the Hub does not hold, or
// zero when every part is stored. UploadedParts is sorted and unique here.
func nextMissingBlobPart(cur BlobUploadCursor) int {
	held := 0
	for n := 1; n <= cur.PartCount; n++ {
		if held < len(cur.UploadedParts) && cur.UploadedParts[held] == n {
			held++
			continue
		}
		return n
	}
	return 0
}

func insertBlobPart(parts []int, n int) []int {
	out := slices.Clone(parts)
	i, found := slices.BinarySearch(out, n)
	if found {
		return out
	}
	return slices.Insert(out, i, n)
}

func (cur BlobUploadCursor) uploadState() blobUploadState {
	return blobUploadState{
		UploadID:      cur.UploadID,
		SHA256:        cur.SHA256,
		Size:          cur.Size,
		PartSize:      cur.PartSize,
		PartCount:     cur.PartCount,
		UploadedParts: cur.UploadedParts,
	}
}

func (c BlobUploadCursor) isZero() bool {
	return c.Version == 0 && c.Phase == "" && c.SHA256 == "" && c.Size == 0 &&
		c.Project == "" && c.SessionKey == "" && c.Kind == "" && c.PartSizeHint == 0 &&
		c.InitBytes == 0 && c.UploadID == "" && c.PartSize == 0 && c.PartCount == 0 &&
		len(c.UploadedParts) == 0 && c.CreatedAt.IsZero() && c.ExpiresAt.IsZero()
}

func blobCursorExpired(cur BlobUploadCursor, now time.Time) bool {
	return !cur.ExpiresAt.IsZero() && !now.Before(cur.ExpiresAt)
}

// resetBlobCursor keeps the object binding and clears the Hub's upload state, so
// the next call sends a new init.
func resetBlobCursor(cur BlobUploadCursor) BlobUploadCursor {
	return BlobUploadCursor{
		Version:      cur.Version,
		Phase:        blobPhaseInit,
		SHA256:       cur.SHA256,
		Size:         cur.Size,
		Project:      cur.Project,
		SessionKey:   cur.SessionKey,
		Kind:         cur.Kind,
		PartSizeHint: cur.PartSizeHint,
	}
}

// proofOfUploadAbsence reports whether the Hub's answer proves that the upload
// named by the cursor no longer exists: 404 (not found or expired) or 410 (gone).
// Protocol and checksum conflicts are not proof, so they are not listed here.
func proofOfUploadAbsence(res *http.Response) bool {
	return res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone
}

func staleBlobError(action string, res *http.Response) error {
	return fmt.Errorf("%w：%w", ErrBlobUploadStale, blobHTTPError(action, res))
}

// verifyBlobFileForInit hashes the whole frozen file once. This is the only
// full-file read in the stepped protocol.
func verifyBlobFileForInit(ctx context.Context, path, digest string, size int64) error {
	file, err := openBlobStepFile(path, size)
	if err != nil {
		return err
	}
	defer file.Close()
	got, n, err := hashBlobFileContext(ctx, file)
	if err != nil {
		return err
	}
	if n != size || got != digest {
		return fmt.Errorf("%w：期望 %s（%d 字节），实际 %s（%d 字节）", ErrBlobFileMismatch, digest, size, got, n)
	}
	return nil
}

func openBlobStepFile(path string, size int64) (*os.File, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("%s 不是普通文件", path)
	}
	if info.Size() != size {
		_ = file.Close()
		return nil, fmt.Errorf("%w：本地大小 %d，游标期望 %d", ErrBlobFileMismatch, info.Size(), size)
	}
	return file, nil
}

// hashBlobFileContext hashes the file in 1 MiB reads and checks the context
// between reads, so a cancelled multi-GiB hash stops promptly.
func hashBlobFileContext(ctx context.Context, file *os.File) (string, int64, error) {
	hasher := sha256.New()
	buf := make([]byte, 1<<20)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", total, err
		}
		n, err := file.Read(buf)
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
			total += int64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", total, err
		}
	}
	return hex.EncodeToString(hasher.Sum(nil)), total, nil
}
