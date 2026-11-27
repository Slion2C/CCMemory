package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	auth "agentrepo/internal/auth"
	content "agentrepo/internal/content"
	"agentrepo/internal/sessions"
)

// blobUploadTimeout bounds one chunk request. The server-wide 30s read
// deadline would cut off a large part on a slow link.
const blobUploadTimeout = 10 * time.Minute

// blobCaller derives the repository scope from the accepted principal. Local
// mode has no authenticator and is the machine owner.
func (s *Server) blobCaller(r *http.Request) (content.BlobCaller, bool, error) {
	if s.Auth == nil {
		return content.BlobCaller{Repos: []string{"*"}, Local: true}, true, nil
	}
	principal, ok := auth.PrincipalFrom(r.Context())
	if !ok || !principal.Authenticated {
		return content.BlobCaller{}, false, nil
	}
	caller := content.BlobCaller{
		Repos:    principal.AllowedRepos,
		DeviceID: principal.DeviceID,
		Admin:    principal.Admin,
	}
	// A copy-scoped request carries an exact session identity in the protocol
	// snapshot. Resolve it before the directory snapshot: the checkpoint upload
	// loop issues one request per part, and this keeps each part PUT from
	// listing the whole directory just to replace the list one line later.
	if id := r.Header.Get("X-AgentRepo-Copy"); id != "" {
		if principal.DeviceID == "" || s.Protocol == nil {
			return content.BlobCaller{}, false, auth.ErrForbidden
		}
		snap, err := s.Protocol.Snapshot(r.Context(), protocolCaller(r))
		if err != nil {
			return content.BlobCaller{}, false, err
		}
		for _, copy := range snap.Copies {
			if copy.ID != id || copy.DeviceID != principal.DeviceID || copy.LineageID != r.Header.Get("X-AgentRepo-Lineage") {
				continue
			}
			for _, state := range snap.States {
				if state.ID == copy.LineageID {
					project := r.Header.Get("X-AgentRepo-Project")
					if len(project) > 8192 {
						return content.BlobCaller{}, false, auth.ErrForbidden
					}
					caller.Sessions = []sessions.Session{{Key: "device:" + copy.DeviceID + ":" + copy.NativeKey, SyncKey: copy.NativeKey, DeviceID: copy.DeviceID, RepoKey: state.RepoKey, Project: project}}
					caller.SessionsProvided = true
					caller.SnapshotProvidedByDevice = map[string]bool{copy.DeviceID: true}
					return caller, true, nil
				}
			}
		}
		return content.BlobCaller{}, false, auth.ErrForbidden
	}
	if svc, ok := s.Sessions.(RepositoryDirectory); ok {
		items, _, err := s.directory().List()
		if err != nil {
			return content.BlobCaller{}, false, err
		}
		caller.Sessions = append([]sessions.Session(nil), items...)
		provided, err := svc.DeviceSnapshotStates()
		if err != nil {
			return content.BlobCaller{}, false, err
		}
		caller.SnapshotProvidedByDevice = provided
		caller.SessionsProvided = provided[principal.DeviceID]
	} else if !caller.Admin && !auth.FullAccess(caller.Repos) {
		return content.BlobCaller{}, false, errors.New("无法读取会话目录")
	}
	return caller, true, nil
}

// blobCallerFor is the shared entry point for blob handlers. A repository
// denial is a 403, never a 500; every other lookup failure is answered with a
// generic 500 while the detail stays in the server log.
func (s *Server) blobCallerFor(w http.ResponseWriter, r *http.Request) (content.BlobCaller, bool) {
	caller, ok, err := s.blobCaller(r)
	if err != nil {
		if errors.Is(err, auth.ErrForbidden) {
			denyRepo(w)
			return content.BlobCaller{}, false
		}
		failInternal(w, r, "无法读取会话目录", err)
		return content.BlobCaller{}, false
	}
	if !ok {
		fail(w, http.StatusUnauthorized, "未登录")
		return content.BlobCaller{}, false
	}
	return caller, true
}

// uploadScopeReader is the narrow read that binds a legacy chunk request (no
// X-AgentRepo-Copy header) to the exact session its upload was admitted for.
// It is optional so a Server whose Blobs implementation does not expose it keeps
// the historical snapshot fallback.
type uploadScopeReader interface {
	UploadScope(ctx context.Context, uploadID string) (ownerDeviceID, sessionKey string, ok bool, err error)
}

// blobCallerForUpload authorizes the upload part/complete routes. A legacy
// (copy-header-less) request whose upload is bound to a session can be answered
// from that one session key, so the part PUT hot path no longer lists the whole
// directory. Everything else keeps the historical snapshot decision unchanged.
func (s *Server) blobCallerForUpload(w http.ResponseWriter, r *http.Request, uploadID string) (content.BlobCaller, bool) {
	if r.Header.Get("X-AgentRepo-Copy") == "" && s.SessionKeys != nil {
		if scope, ok := s.Blobs.(uploadScopeReader); ok {
			ownerDeviceID, sessionKey, found, err := scope.UploadScope(r.Context(), uploadID)
			if err != nil {
				failInternal(w, r, "无法读取上传任务", err)
				return content.BlobCaller{}, false
			}
			if found && sessionKey != "" {
				caller, decided, err := s.exactBlobCaller(r, ownerDeviceID, sessionKey)
				if err != nil {
					if errors.Is(err, auth.ErrForbidden) {
						denyRepo(w)
					} else {
						failInternal(w, r, "无法读取会话", err)
					}
					return content.BlobCaller{}, false
				}
				if decided {
					return caller, true
				}
			}
		}
	}
	return s.blobCallerFor(w, r)
}

// exactBlobCaller resolves one upload-bound session through the injected
// exact-key authorizer. decided=false means the historical snapshot path must
// still answer: the caller is unauthenticated, the upload belongs to another
// device and the caller is not an administrator, or the exact lookup found no
// session (a wildcard Runner may not have reported it yet).
func (s *Server) exactBlobCaller(r *http.Request, ownerDeviceID, sessionKey string) (content.BlobCaller, bool, error) {
	if s.Auth == nil {
		return content.BlobCaller{Repos: []string{"*"}, Local: true}, true, nil
	}
	principal, ok := auth.PrincipalFrom(r.Context())
	if !ok || !principal.Authenticated {
		return content.BlobCaller{}, false, nil
	}
	if principal.DeviceID != ownerDeviceID && !principal.Admin {
		return content.BlobCaller{}, false, nil
	}
	item, found, err := s.SessionKeys.AuthorizeSessionKey(r.Context(), principal.AllowedRepos, sessionKey)
	if err != nil {
		return content.BlobCaller{}, false, err
	}
	if !found {
		return content.BlobCaller{}, false, nil
	}
	return content.BlobCaller{
		Repos:                    principal.AllowedRepos,
		DeviceID:                 principal.DeviceID,
		Admin:                    principal.Admin,
		Sessions:                 []sessions.Session{item},
		SessionsProvided:         true,
		SnapshotProvidedByDevice: map[string]bool{item.DeviceID: true},
	}, true, nil
}

func (s *Server) blobUploadInit(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok := s.blobCallerFor(w, r)
	if !ok {
		return
	}
	var body struct {
		SHA256     string `json:"sha256"`
		Size       int64  `json:"size"`
		PartSize   int64  `json:"partSize"`
		Project    string `json:"project"`
		SessionKey string `json:"sessionKey"`
		Kind       string `json:"kind"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	spec := content.BlobSpec{
		SHA256:     body.SHA256,
		Size:       body.Size,
		PartSize:   body.PartSize,
		Project:    body.Project,
		SessionKey: body.SessionKey,
		Kind:       body.Kind,
	}
	// Blob uploads are the content path that bypasses protocol actions, so a
	// remote-only controller must pause them here as well: otherwise a checkpoint
	// would already be on the Hub by the time checkpoint.put is refused.
	if s.RemoteControlPausedSession(body.SessionKey) {
		fail(w, http.StatusConflict, "remote_control_active")
		return
	}
	if body.SessionKey != "" {
		item, found, err := s.lookupSession(r, body.SessionKey)
		if r.Header.Get("X-AgentRepo-Copy") != "" {
			found = false
			err = nil
			for _, v := range caller.Sessions {
				if v.Key == body.SessionKey {
					item = v
					found = true
					break
				}
			}
		}
		if errors.Is(err, auth.ErrForbidden) {
			denyRepo(w)
			return
		}
		if err != nil {
			failInternal(w, r, "无法读取会话", err)
			return
		}
		if !found {
			fail(w, http.StatusNotFound, "找不到会话，请刷新目录")
			return
		}
		if body.Project != "" && body.Project != item.Project {
			fail(w, http.StatusBadRequest, "会话与仓库不一致")
			return
		}
		spec.Project = item.Project
	}
	state, err := svc.Init(r.Context(), spec, caller)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	response(w, state)
}

func (s *Server) blobUploadStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok := s.blobCallerFor(w, r)
	if !ok {
		return
	}
	state, err := svc.Status(r.Context(), r.PathValue("id"), caller)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	response(w, state)
}

func (s *Server) blobUploadPart(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok := s.blobCallerForUpload(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	partNo, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || partNo < 1 {
		fail(w, http.StatusBadRequest, "分片序号无效")
		return
	}
	// A large part takes far longer than the server-wide 30s read and write
	// timeouts; both apply to this request, so extend each for its duration.
	controller := http.NewResponseController(w)
	deadline := time.Now().Add(blobUploadTimeout)
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)
	body := http.MaxBytesReader(w, r.Body, content.MaxPartSize+1)
	part, err := svc.PutPart(r.Context(), r.PathValue("id"), caller,
		partNo, r.Header.Get("X-Part-SHA256"), body)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	ack := map[string]any{"partNo": part.PartNo, "sha256": part.SHA256, "size": part.Size}
	// Part durability is independent of a best-effort expiry refresh/status
	// read. Never turn a committed part into an error because metadata is
	// temporarily unavailable; older clients safely ignore this extra field.
	if state, err := svc.Status(r.Context(), r.PathValue("id"), caller); err == nil && !state.ExpiresAt.IsZero() {
		ack["expiresAt"] = state.ExpiresAt
	}
	response(w, ack)
}

func (s *Server) blobUploadComplete(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok := s.blobCallerForUpload(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	// Complete walks and re-hashes the whole object, which can outlast the
	// 30s write timeout even though the response itself is small. The client
	// would otherwise see a dropped connection for a successful merge.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	result, err := svc.Complete(r.Context(), r.PathValue("id"), caller)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	response(w, map[string]any{
		"sha256":       result.Object.SHA256,
		"size":         result.Object.Size,
		"deduplicated": result.Deduplicated,
		"ref": map[string]string{
			"project":       result.Ref.Project,
			"sessionKey":    result.Ref.SessionKey,
			"kind":          result.Ref.Kind,
			"ownerDeviceId": result.Ref.OwnerDeviceID,
		},
	})
}

func (s *Server) blobUploadAbort(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok := s.blobCallerFor(w, r)
	if !ok {
		return
	}
	if err := svc.Abort(r.Context(), r.PathValue("id"), caller); err != nil {
		writeBlobError(w, err)
		return
	}
	response(w, map[string]string{"status": "aborted"})
}

func (s *Server) blobDownload(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok := s.blobCallerFor(w, r)
	if !ok {
		return
	}
	sha := r.PathValue("sha256")
	blobs := svc
	if _, err := blobs.AuthorizedRef(r.Context(), sha, caller); err != nil {
		writeBlobError(w, err)
		return
	}
	file, object, err := blobs.OpenObject(r.Context(), sha)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	defer file.Close()

	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", object.SHA256))
	w.Header().Set("ETag", `"`+object.SHA256+`"`)
	w.Header().Set("X-Content-SHA256", object.SHA256)
	w.Header().Set("Accept-Ranges", "bytes")
	s.serveAuthenticatedContent(w, r, object.SHA256, object.CreatedAt, file, func() { _ = file.Close() })
}

func (s *Server) blobVerifyOne(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok := s.blobCallerFor(w, r)
	if !ok {
		return
	}
	sha := r.PathValue("sha256")
	if _, err := svc.AuthorizedRef(r.Context(), sha, caller); err != nil {
		writeBlobError(w, err)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	report, err := svc.VerifyObject(r.Context(), sha)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	response(w, report)
}

func (s *Server) contentVerify(w http.ResponseWriter, r *http.Request) {
	if s.Auth != nil {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
	}
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	report, err := svc.VerifyAll(r.Context())
	if err != nil {
		failInternal(w, r, "无法校验内容目录", err)
		return
	}
	response(w, report)
}

// writeBlobError maps CAS errors to the shared JSON error shape. Repo denials
// must not go through writeHubError, which would turn them into 400s.
func writeBlobError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	switch {
	case errors.Is(err, auth.ErrForbidden):
		denyRepo(w)
	case errors.Is(err, content.ErrBlobNotFound), errors.Is(err, content.ErrUploadNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, content.ErrBlobQuotaExceeded):
		w.Header().Set("Retry-After", "60")
		fail(w, http.StatusTooManyRequests, "blob upload quota exceeded")
	case errors.Is(err, content.ErrBlobIncomplete), errors.Is(err, content.ErrBlobConflict):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, content.ErrPartHashMismatch), errors.Is(err, content.ErrBlobHashMismatch):
		fail(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, content.ErrBlobTooLarge), errors.As(err, &maxErr):
		fail(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, content.ErrPartSizeMismatch), errors.Is(err, content.ErrBlobBadRequest):
		fail(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, content.ErrBlobCorrupt):
		fail(w, http.StatusGone, err.Error())
	default:
		log.Printf("httpapi: blob request: %v", err)
		fail(w, http.StatusInternalServerError, "内容操作失败")
	}
}

func (s *Server) blobService() (ContentService, bool) { return s.Blobs, s.Blobs != nil }
