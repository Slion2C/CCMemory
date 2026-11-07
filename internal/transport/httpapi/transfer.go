package httpapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/auth"
	"agentrepo/internal/content"
	"agentrepo/internal/sessions"
)

// transferManifest grants only files in the selected native closure. A target
// device never gets the source device's bearer token or a global CAS grant.
func (s *Server) transferManifest(ctx context.Context, source sessions.RunView, digest string) (agentstate.Manifest, error) {
	return s.verifyNativeManifest(ctx, source, digest, content.BlobCaller{DeviceID: source.DeviceID, Repos: []string{"*"}})
}

// verifyNativeManifest checks ownership, native identity and every CAS object
// in one place; callers choose the authorization scope before invoking it.
func (s *Server) verifyNativeManifest(ctx context.Context, source sessions.RunView, digest string, caller content.BlobCaller) (agentstate.Manifest, error) {
	var m agentstate.Manifest
	if s.Blobs == nil || s.StateEngine == nil {
		return m, sessions.ErrExecutionConflict
	}
	check := func(sha string) error {
		ref, err := s.Blobs.AuthorizedRef(ctx, sha, caller)
		if err != nil {
			return err
		}
		if ref.OwnerDeviceID != source.DeviceID || ref.SessionKey != "device:"+source.DeviceID+":"+source.NativeKey {
			return sessions.ErrExecutionConflict
		}
		v, err := s.Blobs.VerifyObject(ctx, sha)
		if err != nil {
			return err
		}
		if !v.OK {
			return fmt.Errorf("快照文件校验失败")
		}
		return nil
	}
	if err := check(digest); err != nil {
		return m, err
	}
	f, _, err := s.Blobs.OpenObject(ctx, digest)
	if err != nil {
		return m, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4<<20))
	f.Close()
	if err != nil {
		return m, err
	}
	m, err = s.StateEngine.ReadManifest(raw)
	if err != nil {
		return m, err
	}
	if m.SessionKey != source.NativeKey {
		return m, sessions.ErrExecutionConflict
	}
	for _, file := range m.Files {
		if err = check(file.SHA256); err != nil {
			return m, err
		}
	}
	return m, nil
}

func (s *Server) transferPackage(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFrom(r.Context())
	if s.Executions == nil {
		fail(w, 404, "接口不存在")
		return
	}
	e, err := s.Executions.Get(r.Context(), r.PathValue("key"))
	if err != nil {
		executionError(w, err)
		return
	}
	t := e.Transfer
	if t == nil || p.DeviceID != t.Target.DeviceID || (t.Phase != "target" && t.Phase != "importing") {
		fail(w, 403, "无权读取此恢复包")
		return
	}
	scope, err := s.executionScope(p)
	if err != nil || !executionVisible(e, p, scope) {
		denyRepo(w)
		return
	}
	ds, err := s.Devices.List(r.Context())
	if err != nil {
		executionError(w, err)
		return
	}
	online := false
	for _, d := range ds {
		if d.ID == t.Target.DeviceID && d.Online && d.RuntimeID == t.Target.RuntimeID {
			online = true
		}
	}
	if !online {
		executionError(w, sessions.ErrExecutionFenced)
		return
	}
	digest := t.PreviewSHA
	if t.Phase == "importing" {
		h := e.Handoffs[t.ID]
		if h.Evidence == nil {
			executionError(w, sessions.ErrExecutionConflict)
			return
		}
		digest = h.Evidence.ManifestSHA256
	}
	m, err := s.transferManifest(r.Context(), t.Source, digest)
	if err != nil {
		executionError(w, err)
		return
	}
	hash := r.PathValue("sha256")
	allowed := hash == digest
	for _, f := range m.Files {
		if f.SHA256 == hash {
			allowed = true
		}
	}
	if !allowed {
		fail(w, 403, "文件不属于本次接力清单")
		return
	}
	f, obj, err := s.Blobs.OpenObject(r.Context(), hash)
	if err != nil {
		executionError(w, err)
		return
	}
	defer f.Close()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "application/octet-stream")
	s.serveAuthenticatedContent(w, r, hash, time.Time{}, io.NewSectionReader(f, 0, obj.Size), func() { _ = f.Close() })
}
