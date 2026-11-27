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
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	atomicfile "agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner"
)

// ErrBlobDigestMismatch means the bytes received from the hub do not hash to
// the value that was requested. The destination is left untouched.
var ErrBlobDigestMismatch = errors.New("下载内容与期望哈希不一致")

// BlobMeta describes where an uploaded object belongs. PartSize 0 lets the
// hub pick its default; the state returned by init always carries the size
// actually in use.
type BlobMeta struct {
	Project    string
	SessionKey string
	Kind       string
	PartSize   int64
}

// BlobClient transfers content-addressed objects over the hub HTTP API. It is
// independent of the control websocket, so a large transfer never delays
// heartbeats.
type BlobClient struct {
	LineageID string
	CopyID    string
	Project   string
	// DownloadPrefix scopes a restore to the Hub-authorized handoff package.
	DownloadPrefix string
	HubURL         string
	Token          string
	HTTPClient     *http.Client
	// Attempts bounds how many times one part request is tried. Values below
	// one mean the default of three.
	Attempts int
	// OnSend is called with the bytes of each request body before it is sent,
	// including every retry. A non-nil error stops the transfer before the send.
	// Live uploads charge their budget here. A dedupe hit sends no part, so it
	// is never charged as payload.
	OnSend func(n int64) error
	// OnUploadPlan checks the actual upload state returned by the Hub before
	// allocating or reading parts. initBodyBytes is the exact init JSON sent;
	// maxUnsentPartBytes respects the Hub's part size and already stored parts.
	// Nil preserves the existing transfer behavior. The hook must not change
	// upload offsets or assume its requested part-size hint was accepted.
	OnUploadPlan func(initBodyBytes, maxUnsentPartBytes int64) error
	// PreparedFile, when set, lets the stepped init skip the whole-file hash of
	// the file it names. It is valid only for a private, immutable frozen object.
	// See PrepareFrozenBlob. It is never serialized, so JSON cannot forge it.
	PreparedFile *FrozenBlobProof `json:"-"`
}

var blobTransferClient = &http.Client{}

type blobUploadState struct {
	UploadID      string    `json:"uploadId"`
	SHA256        string    `json:"sha256"`
	Size          int64     `json:"size"`
	PartSize      int64     `json:"partSize"`
	PartCount     int       `json:"partCount"`
	UploadedParts []int     `json:"uploadedParts"`
	Deduplicated  bool      `json:"deduplicated"`
	CreatedAt     time.Time `json:"createdAt"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

// Upload hashes path, creates or resumes an upload, sends only the parts the
// hub does not already hold, and completes it. The returned digest is the
// whole-file SHA-256 used as the object address.
func (c *BlobClient) Upload(ctx context.Context, path string, meta BlobMeta) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return "", err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return "", fmt.Errorf("%s 不是普通文件", path)
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(hasher.Sum(nil))

	state, err := c.init(ctx, digest, info.Size(), meta)
	if err != nil {
		return "", err
	}
	if state.Deduplicated {
		return digest, nil
	}
	if state.SHA256 != digest || state.Size != info.Size() {
		return "", errors.New("上传状态与本地文件不一致")
	}
	if c.OnUploadPlan != nil {
		initBytes, err := meta.InitRequestSize(digest, info.Size())
		if err != nil {
			return "", err
		}
		maxUnsent, err := maxUnsentBlobPart(state)
		if err != nil {
			return "", err
		}
		if err := c.OnUploadPlan(initBytes, maxUnsent); err != nil {
			return "", err
		}
	}
	if err := c.uploadParts(ctx, path, state); err != nil {
		return "", err
	}
	if err := c.complete(ctx, state.UploadID, digest); err != nil {
		return "", err
	}
	return digest, nil
}

// InitRequestSize returns the exact JSON body size used to initiate an upload.
// Planners may reserve this overhead without sending a request or charging it.
func (m BlobMeta) InitRequestSize(digest string, size int64) (int64, error) {
	body, err := blobInitBody(digest, size, m)
	return int64(len(body)), err
}

func blobInitBody(digest string, size int64, meta BlobMeta) ([]byte, error) {
	return json.Marshal(map[string]any{
		"sha256":     digest,
		"size":       size,
		"partSize":   meta.PartSize,
		"project":    meta.Project,
		"sessionKey": meta.SessionKey,
		"kind":       meta.Kind,
	})
}

func (c *BlobClient) init(ctx context.Context, digest string, size int64, meta BlobMeta) (blobUploadState, error) {
	body, err := blobInitBody(digest, size, meta)
	if err != nil {
		return blobUploadState{}, err
	}
	if c.OnSend != nil {
		if err := c.OnSend(int64(len(body))); err != nil {
			return blobUploadState{}, err
		}
	}
	req, err := c.request(ctx, http.MethodPost, "/api/hub/blob-uploads", bytes.NewReader(body))
	if err != nil {
		return blobUploadState{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.do(req)
	if err != nil {
		return blobUploadState{}, err
	}
	defer closeBlobBody(res)
	if err := blobStatus("创建上传任务", res); err != nil {
		return blobUploadState{}, err
	}
	var state blobUploadState
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&state); err != nil {
		return blobUploadState{}, fmt.Errorf("上传任务响应无效：%w", err)
	}
	if !state.Deduplicated && (state.UploadID == "" || state.PartSize <= 0) {
		return blobUploadState{}, errors.New("上传任务响应无效")
	}
	return state, nil
}

// maxUnsentBlobPart inspects the Hub's actual resume state, not the new init
// hint. It does not allocate part-sized buffers or iterate over missing parts.
func maxUnsentBlobPart(state blobUploadState) (int64, error) {
	if state.Size < 0 || state.PartSize <= 0 || state.PartCount < 0 {
		return 0, errors.New("上传任务分片状态无效")
	}
	expected := int64(0)
	if state.Size > 0 {
		expected = (state.Size-1)/state.PartSize + 1
	}
	if expected != int64(state.PartCount) {
		return 0, errors.New("上传任务分片数与对象大小不一致")
	}
	stored := make(map[int]bool, len(state.UploadedParts))
	fullStored := 0
	for _, n := range state.UploadedParts {
		if n < 1 || n > state.PartCount {
			return 0, errors.New("上传任务已存分片编号无效")
		}
		if !stored[n] && n < state.PartCount {
			fullStored++
		}
		stored[n] = true
	}
	if state.PartCount == 0 {
		return 0, nil
	}
	if fullStored < state.PartCount-1 {
		return state.PartSize, nil
	}
	if !stored[state.PartCount] {
		return state.Size - int64(state.PartCount-1)*state.PartSize, nil
	}
	return 0, nil
}

func (c *BlobClient) uploadParts(ctx context.Context, path string, state blobUploadState) error {
	if state.PartCount == 0 {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	uploaded := make(map[int]bool, len(state.UploadedParts))
	for _, n := range state.UploadedParts {
		uploaded[n] = true
	}
	buf := make([]byte, state.PartSize)
	for n := 1; n <= state.PartCount; n++ {
		start := int64(n-1) * state.PartSize
		expected := min(state.PartSize, state.Size-start)
		if uploaded[n] {
			continue
		}
		if _, err := file.Seek(start, io.SeekStart); err != nil {
			return err
		}
		chunk := buf[:expected]
		if _, err := io.ReadFull(file, chunk); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("文件在第 %d 片处意外结束", n)
			}
			return err
		}
		if err := c.putPart(ctx, state.UploadID, n, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (c *BlobClient) putPart(ctx context.Context, uploadID string, partNo int, chunk []byte) error {
	sum := sha256.Sum256(chunk)
	digest := hex.EncodeToString(sum[:])
	path := fmt.Sprintf("/api/hub/blob-uploads/%s/parts/%d", uploadID, partNo)
	attempts := c.Attempts
	if attempts < 1 {
		attempts = 3
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := c.request(ctx, http.MethodPut, path, bytes.NewReader(chunk))
		if err != nil {
			return err
		}
		// Every attempt puts the chunk on the wire, so every attempt is charged.
		if c.OnSend != nil {
			if err := c.OnSend(int64(len(chunk))); err != nil {
				return err
			}
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Part-SHA256", digest)
		res, err := c.do(req)
		if err != nil {
			lastErr = err
		} else {
			err = blobStatus(fmt.Sprintf("上传第 %d 片", partNo), res)
			closeBlobBody(res)
			if err == nil {
				return nil
			}
			lastErr = err
			// Only transport faults and server errors are worth another attempt. A 429
			// is a quota decision, and an immediate retry would only be refused again.
			if res.StatusCode < 500 {
				return lastErr
			}
		}
		if attempt < attempts {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
			}
		}
	}
	return lastErr
}

func (c *BlobClient) complete(ctx context.Context, uploadID, digest string) error {
	req, err := c.request(ctx, http.MethodPost,
		"/api/hub/blob-uploads/"+uploadID+"/complete", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Completion also has a request body. Charge every attempt before it leaves,
	// including a repeated completion after an earlier response was lost.
	if c.OnSend != nil {
		if err := c.OnSend(int64(len("{}"))); err != nil {
			return err
		}
	}
	res, err := c.do(req)
	if err != nil {
		return err
	}
	defer closeBlobBody(res)
	if err := blobStatus("完成上传", res); err != nil {
		return err
	}
	var out struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return fmt.Errorf("完成上传响应无效：%w", err)
	}
	if out.SHA256 != digest {
		return fmt.Errorf("完成上传返回的哈希 %q 与本地 %q 不一致", out.SHA256, digest)
	}
	return nil
}

// Download fetches a whole object into dest. A partial or mismatching transfer
// never reaches dest: it is written to a sibling temp file and only renamed
// after the whole-file hash matches.
func (c *BlobClient) Download(ctx context.Context, digest, dest string) error {
	digest = normalizeDigest(digest)
	if !validDigest(digest) {
		return errors.New("无效的内容哈希")
	}
	prefix := c.DownloadPrefix
	if prefix == "" {
		prefix = "/api/hub/blobs/"
	}
	req, err := c.request(ctx, http.MethodGet, prefix+digest, nil)
	if err != nil {
		return err
	}
	res, err := c.do(req)
	if err != nil {
		return err
	}
	defer closeBlobBody(res)
	if err := blobStatus("下载内容", res); err != nil {
		return err
	}

	temp, err := os.CreateTemp(filepath.Dir(dest), ".agentrepo-blob-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(temp, hasher), res.Body); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempName)
		return fmt.Errorf("下载内容失败：%w", err)
	}
	if got := hex.EncodeToString(hasher.Sum(nil)); got != digest {
		_ = temp.Close()
		_ = os.Remove(tempName)
		return fmt.Errorf("%w：期望 %s，实际 %s", ErrBlobDigestMismatch, digest, got)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempName)
		return err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempName)
		return err
	}
	if err := atomicfile.Replace(tempName, dest); err != nil {
		_ = os.Remove(tempName)
		return err
	}
	return nil
}

// DownloadRange copies length bytes starting at offset to w. A single range
// cannot prove the whole object's integrity; callers that need that use
// Download or a verify endpoint.
func (c *BlobClient) DownloadRange(ctx context.Context, digest string, offset, length int64, w io.Writer) error {
	digest = normalizeDigest(digest)
	if !validDigest(digest) {
		return errors.New("无效的内容哈希")
	}
	if offset < 0 || length <= 0 || offset > math.MaxInt64-length {
		return errors.New("无效的分段范围")
	}
	req, err := c.request(ctx, http.MethodGet, "/api/hub/blobs/"+digest, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	res, err := c.do(req)
	if err != nil {
		return err
	}
	defer closeBlobBody(res)
	if res.StatusCode == http.StatusUnauthorized {
		return runner.ErrUnauthorized
	}
	if res.StatusCode != http.StatusPartialContent {
		return blobHTTPError("下载分段", res)
	}
	// Refuse a truncated response before writing anything to w.
	if res.ContentLength >= 0 && res.ContentLength != length {
		return fmt.Errorf("分段长度不符：期望 %d，响应 %d", length, res.ContentLength)
	}
	if _, err := io.CopyN(w, res.Body, length); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("分段内容不完整")
		}
		return fmt.Errorf("读取分段内容失败：%w", err)
	}
	return nil
}

func (c *BlobClient) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	endpoint, err := apiURL(c.HubURL, path)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
		if c.CopyID != "" {
			req.Header.Set("X-AgentRepo-Copy", c.CopyID)
			req.Header.Set("X-AgentRepo-Lineage", c.LineageID)
			req.Header.Set("X-AgentRepo-Project", c.Project)
		}
	}
	return req, nil
}

func (c *BlobClient) do(req *http.Request) (*http.Response, error) {
	client := c.HTTPClient
	if client == nil {
		client = hubHTTP(blobTransferClient)
	}
	return client.Do(req)
}

func blobStatus(action string, res *http.Response) error {
	if res.StatusCode == http.StatusUnauthorized {
		return runner.ErrUnauthorized
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	return blobHTTPError(action, res)
}

func blobHTTPError(action string, res *http.Response) error {
	// A quota refusal is typed and static. Its body is not read into the message.
	if res.StatusCode == http.StatusTooManyRequests {
		return blobThrottleError(res)
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	detail := strings.TrimSpace(string(raw))
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &payload) == nil && strings.TrimSpace(payload.Error) != "" {
		detail = payload.Error
	}
	if detail == "" {
		return fmt.Errorf("%s失败（HTTP %d）", action, res.StatusCode)
	}
	return fmt.Errorf("%s失败（HTTP %d）：%s", action, res.StatusCode, detail)
}

func closeBlobBody(res *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	_ = res.Body.Close()
}

func normalizeDigest(digest string) string {
	return strings.ToLower(strings.TrimSpace(digest))
}

func validDigest(digest string) bool {
	if len(digest) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
