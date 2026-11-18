package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"agentrepo/internal/devices"
)

const (
	maxPromptAttachment = 10 << 20
	promptAttachmentTTL = 20 * time.Second
)

func imageMIME(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 6 && strings.HasPrefix(string(data[:6]), "GIF87a"):
		return "image/gif"
	case len(data) >= 6 && strings.HasPrefix(string(data[:6]), "GIF89a"):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	default:
		return ""
	}
}

func cleanAttachmentName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "\\", "/")
	if index := strings.LastIndex(name, "/"); index >= 0 {
		name = name[index+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"|?*`, r) {
			return '-'
		}
		return r
	}, name)
	name = strings.TrimRight(name, ". ")
	if len(name) > 128 {
		ext := ""
		if index := strings.LastIndex(name, "."); index >= 0 {
			ext = name[index:]
		}
		name = name[:128-len(ext)] + ext
	}
	return name
}

func randomRequestID() string {
	var value [12]byte
	if _, err := rand.Read(value[:]); err != nil {
		return fmt.Sprintf("att-%d", time.Now().UnixNano())
	}
	return "att-" + hex.EncodeToString(value[:])
}

func (s *Server) promptAttachmentUpload(w http.ResponseWriter, r *http.Request) {
	if s.PromptAttachments == nil || s.Protocol == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	caller := protocolCaller(r)
	id := r.PathValue("id")
	if _, err := s.Protocol.Session(r.Context(), caller, id); err != nil {
		fail(w, http.StatusNotFound, "会话不存在")
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxPromptAttachment+1)
	raw, err := io.ReadAll(body)
	if err != nil || len(raw) > maxPromptAttachment {
		fail(w, http.StatusBadRequest, "图片超过 10 MiB 上限")
		return
	}
	mime := imageMIME(raw)
	if mime == "" {
		fail(w, http.StatusBadRequest, "仅支持 PNG、JPEG、WebP、GIF 图片")
		return
	}
	rawName, _ := url.PathUnescape(r.Header.Get("X-Filename"))
	name := cleanAttachmentName(rawName)
	if name == "" {
		name = "image"
	}
	attachment, err := s.PromptAttachments.Put(bytes.NewReader(raw), maxPromptAttachment, id, name, mime)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	response(w, attachment)
}

func (s *Server) promptAttachmentDownload(w http.ResponseWriter, r *http.Request) {
	if s.PromptAttachments == nil || s.Protocol == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	id, sha := r.PathValue("id"), r.PathValue("sha")
	// Both an administrator session and the owning Runner use this route. The
	// protocol session lookup enforces repository visibility for either caller.
	if _, err := s.Protocol.Session(r.Context(), protocolCaller(r), id); err != nil {
		fail(w, http.StatusNotFound, "会话或附件不存在")
		return
	}
	attachment, reader, err := s.PromptAttachments.Open(id, sha)
	if err != nil {
		fail(w, http.StatusNotFound, "附件不存在")
		return
	}
	defer reader.Close()
	w.Header().Set("Content-Type", attachment.MIME)
	w.Header().Set("Content-Length", fmt.Sprint(attachment.Size))
	w.Header().Set("Content-Disposition", "attachment; filename=\""+strings.ReplaceAll(attachment.Name, "\"", "")+"\"")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, reader)
}

func (s *Server) promptAttachmentMaterialize(w http.ResponseWriter, r *http.Request) {
	if s.PromptAttachments == nil || s.Protocol == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	caller := protocolCaller(r)
	var body struct {
		RequestID string `json:"requestId"`
		RunID     string `json:"runId"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	id, sha := r.PathValue("id"), r.PathValue("sha")
	view, err := s.Protocol.Session(r.Context(), caller, id)
	if err != nil {
		fail(w, http.StatusNotFound, "会话不存在")
		return
	}
	run, ok := view.State.Runs[body.RunID]
	if !ok || run.Runtime.DeviceID == "" {
		fail(w, http.StatusConflict, "目标运行不存在")
		return
	}
	if run.State != "running" {
		fail(w, http.StatusConflict, "会话运行中才能添加图片")
		return
	}
	if run.WorkspacePath == "" {
		fail(w, http.StatusConflict, "目标运行没有工作区")
		return
	}
	attachment, err := s.PromptAttachments.Meta(id, sha)
	if err != nil {
		fail(w, http.StatusNotFound, "附件不存在")
		return
	}
	requestID := body.RequestID
	if requestID == "" {
		requestID = randomRequestID()
	}
	result, err := s.materializePromptAttachment(r.Context(), run.Runtime.DeviceID, devices.PromptAttachment{
		RequestID:     requestID,
		SessionKey:    id,
		RunID:         body.RunID,
		WorkspacePath: run.WorkspacePath,
		SHA256:        attachment.SHA256,
		Name:          attachment.Name,
	})
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	response(w, map[string]string{"requestId": requestID, "sha256": attachment.SHA256, "path": result.Path})
}

func (s *Server) registerPromptCommands(deviceID string, commands chan devices.Presence) {
	s.promptCommandMu.Lock()
	defer s.promptCommandMu.Unlock()
	if s.promptCommands == nil {
		s.promptCommands = map[string]chan devices.Presence{}
	}
	s.promptCommands[deviceID] = commands
}

func (s *Server) unregisterPromptCommands(deviceID string, commands chan devices.Presence) {
	s.promptCommandMu.Lock()
	defer s.promptCommandMu.Unlock()
	if s.promptCommands[deviceID] == commands {
		delete(s.promptCommands, deviceID)
	}
}

func (s *Server) resolvePromptAttachment(result devices.PromptAttachment) {
	s.promptCommandMu.Lock()
	waiter := s.promptWaiters[result.RequestID]
	delete(s.promptWaiters, result.RequestID)
	s.promptCommandMu.Unlock()
	if waiter != nil {
		select {
		case waiter <- result:
		default:
		}
	}
}

func (s *Server) materializePromptAttachment(ctx context.Context, deviceID string, attachment devices.PromptAttachment) (devices.PromptAttachment, error) {
	waiter := make(chan devices.PromptAttachment, 1)
	s.promptCommandMu.Lock()
	if s.promptWaiters == nil {
		s.promptWaiters = map[string]chan devices.PromptAttachment{}
	}
	s.promptWaiters[attachment.RequestID] = waiter
	commands := s.promptCommands[deviceID]
	s.promptCommandMu.Unlock()
	defer func() {
		s.promptCommandMu.Lock()
		if s.promptWaiters[attachment.RequestID] == waiter {
			delete(s.promptWaiters, attachment.RequestID)
		}
		s.promptCommandMu.Unlock()
	}()
	if commands == nil {
		return devices.PromptAttachment{}, errors.New("目标 Runner 不在线")
	}
	select {
	case commands <- devices.Presence{Type: "attachment.put", PromptAttachment: &attachment}:
	case <-ctx.Done():
		return devices.PromptAttachment{}, ctx.Err()
	default:
		return devices.PromptAttachment{}, errors.New("Runner 控制通道繁忙，请重试")
	}
	timer := time.NewTimer(promptAttachmentTTL)
	defer timer.Stop()
	select {
	case result := <-waiter:
		if result.Error != "" {
			return devices.PromptAttachment{}, errors.New(result.Error)
		}
		return result, nil
	case <-ctx.Done():
		return devices.PromptAttachment{}, ctx.Err()
	case <-timer.C:
		return devices.PromptAttachment{}, errors.New("等待 Runner 写入图片超时")
	}
}
