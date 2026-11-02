package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/service/hub"
)

// blobUploadTimeout bounds one chunk request. The server-wide 30s read
// deadline would cut off a large part on a slow link.
const blobUploadTimeout = 10 * time.Minute

func (s *Server) blobService() (*hub.Service, bool) {
	svc, ok := s.Hub.(*hub.Service)
	if !ok || svc == nil || svc.Blobs() == nil {
		return nil, false
	}
	return svc, true
}

// blobCaller derives the repository scope from the accepted principal. Local
// mode has no authenticator and is the machine owner.
func (s *Server) blobCaller(r *http.Request) (hub.BlobCaller, bool, error) {
	if s.Auth == nil {
		return hub.BlobCaller{Repos: []string{"*"}, Local: true}, true, nil
	}
	principal, ok := hub.PrincipalFrom(r.Context())
	if !ok || !principal.Authenticated {
		return hub.BlobCaller{}, false, nil
	}
	caller := hub.BlobCaller{
		Repos:    principal.AllowedRepos,
		DeviceID: principal.DeviceID,
		Admin:    principal.Admin,
	}
	if svc, ok := s.Hub.(*hub.Service); ok && svc != nil {
		items, _, err := svc.List()
		if err != nil {
			return hub.BlobCaller{}, false, err
		}
		caller.Sessions = append([]model.Session(nil), items...)
		provided, err := svc.DeviceSnapshotStates()
		if err != nil {
			return hub.BlobCaller{}, false, err
		}
		caller.SnapshotProvidedByDevice = provided
		caller.SessionsProvided = provided[principal.DeviceID]
	} else if !caller.Admin && !hub.FullAccess(caller.Repos) {
		return hub.BlobCaller{}, false, errors.New("无法读取会话目录")
	}
	return caller, true, nil
}

func (s *Server) blobUploadInit(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok, callerErr := s.blobCaller(r)
	if callerErr != nil {
		fail(w, http.StatusInternalServerError, "无法读取会话目录："+callerErr.Error())
		return
	}
	if !ok {
		fail(w, http.StatusUnauthorized, "未登录")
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
	spec := hub.BlobSpec{
		SHA256:     body.SHA256,
		Size:       body.Size,
		PartSize:   body.PartSize,
		Project:    body.Project,
		SessionKey: body.SessionKey,
		Kind:       body.Kind,
	}
	if body.SessionKey != "" {
		item, found, err := s.lookupSession(r, body.SessionKey)
		if errors.Is(err, hub.ErrForbidden) {
			denyRepo(w)
			return
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, "无法读取会话："+err.Error())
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
	state, err := svc.Blobs().Init(r.Context(), spec, caller)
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
	caller, ok, callerErr := s.blobCaller(r)
	if callerErr != nil {
		fail(w, http.StatusInternalServerError, "无法读取会话目录："+callerErr.Error())
		return
	}
	if !ok {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	state, err := svc.Blobs().Status(r.Context(), r.PathValue("id"), caller)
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
	caller, ok, callerErr := s.blobCaller(r)
	if callerErr != nil {
		fail(w, http.StatusInternalServerError, "无法读取会话目录："+callerErr.Error())
		return
	}
	if !ok {
		fail(w, http.StatusUnauthorized, "未登录")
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
	body := http.MaxBytesReader(w, r.Body, hub.MaxPartSize+1)
	part, err := svc.Blobs().PutPart(r.Context(), r.PathValue("id"), caller,
		partNo, r.Header.Get("X-Part-SHA256"), body)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	response(w, map[string]any{
		"partNo": part.PartNo,
		"sha256": part.SHA256,
		"size":   part.Size,
	})
}

func (s *Server) blobUploadComplete(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok, callerErr := s.blobCaller(r)
	if callerErr != nil {
		fail(w, http.StatusInternalServerError, "无法读取会话目录："+callerErr.Error())
		return
	}
	if !ok {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	// Complete walks and re-hashes the whole object, which can outlast the
	// 30s write timeout even though the response itself is small. The client
	// would otherwise see a dropped connection for a successful merge.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	result, err := svc.Blobs().Complete(r.Context(), r.PathValue("id"), caller)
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
	caller, ok, callerErr := s.blobCaller(r)
	if callerErr != nil {
		fail(w, http.StatusInternalServerError, "无法读取会话目录："+callerErr.Error())
		return
	}
	if !ok {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	if err := svc.Blobs().Abort(r.Context(), r.PathValue("id"), caller); err != nil {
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
	caller, ok, callerErr := s.blobCaller(r)
	if callerErr != nil {
		fail(w, http.StatusInternalServerError, "无法读取会话目录："+callerErr.Error())
		return
	}
	if !ok {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	sha := r.PathValue("sha256")
	blobs := svc.Blobs()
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
	http.ServeContent(w, r, object.SHA256, object.CreatedAt, file)
}

func (s *Server) blobVerifyOne(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.blobService()
	if !ok {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	caller, ok, callerErr := s.blobCaller(r)
	if callerErr != nil {
		fail(w, http.StatusInternalServerError, "无法读取会话目录："+callerErr.Error())
		return
	}
	if !ok {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	sha := r.PathValue("sha256")
	if _, err := svc.Blobs().AuthorizedRef(r.Context(), sha, caller); err != nil {
		writeBlobError(w, err)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	report, err := svc.Blobs().VerifyObject(r.Context(), sha)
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
	report, err := svc.VerifyContent(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "无法校验内容目录："+err.Error())
		return
	}
	response(w, report)
}

// writeBlobError maps CAS errors to the shared JSON error shape. Repo denials
// must not go through writeHubError, which would turn them into 400s.
func writeBlobError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	switch {
	case errors.Is(err, hub.ErrForbidden):
		denyRepo(w)
	case errors.Is(err, hub.ErrBlobNotFound), errors.Is(err, hub.ErrUploadNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, hub.ErrBlobIncomplete), errors.Is(err, hub.ErrBlobConflict):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, hub.ErrPartHashMismatch), errors.Is(err, hub.ErrBlobHashMismatch):
		fail(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, hub.ErrBlobTooLarge), errors.As(err, &maxErr):
		fail(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, hub.ErrPartSizeMismatch), errors.Is(err, hub.ErrBlobBadRequest):
		fail(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, hub.ErrBlobCorrupt):
		fail(w, http.StatusGone, err.Error())
	default:
		fail(w, http.StatusInternalServerError, err.Error())
	}
}
