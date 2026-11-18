package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

// pickerJobTTL bounds how long a finished chooser result stays readable. The
// browser polls the status route; a slow dialog is still bounded by the picker
// context below.
const pickerJobTTL = 2 * time.Minute

// pickerTimeout is deliberately longer than the HTTP request timeout because
// the native dialog blocks until the user acts or closes it.
const pickerTimeout = 10 * time.Minute

type pickerJob struct {
	status  string
	path    string
	err     string
	created time.Time
}

func pickerID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(raw[:])
}

func (s *Server) pickerEnabled() bool {
	// Hub mode sets Auth; the picker is a local-machine capability only.
	return s.Auth == nil && s.DirectoryPicker != nil
}

// pickDirectoryStart launches the native chooser in the background and returns
// a ticket. The dialog may stay open longer than one HTTP response; the client
// polls pickDirectoryStatus until it finishes.
func (s *Server) pickDirectoryStart(w http.ResponseWriter, r *http.Request) {
	if !s.pickerEnabled() {
		fail(w, http.StatusNotFound, "当前模式不支持目录选择")
		return
	}
	s.pickerMu.Lock()
	if s.pickerActive {
		s.pickerMu.Unlock()
		fail(w, http.StatusConflict, "已有一个目录选择窗口在等待操作")
		return
	}
	s.prunePickerJobsLocked(time.Now())
	id := pickerID()
	if id == "" {
		s.pickerMu.Unlock()
		fail(w, http.StatusInternalServerError, "无法创建目录选择请求")
		return
	}
	job := &pickerJob{status: "pending", created: time.Now()}
	if s.pickerJobs == nil {
		s.pickerJobs = map[string]*pickerJob{}
	}
	s.pickerJobs[id] = job
	s.pickerActive = true
	s.pickerMu.Unlock()

	picker := s.DirectoryPicker
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), pickerTimeout)
		defer cancel()
		path, err := picker(ctx)
		s.pickerMu.Lock()
		defer s.pickerMu.Unlock()
		job.created = time.Now()
		switch {
		case err != nil:
			job.status, job.err = "failed", err.Error()
		case strings.TrimSpace(path) == "":
			job.status = "canceled"
		default:
			job.status, job.path = "selected", strings.TrimSpace(path)
		}
		s.pickerActive = false
	}()
	response(w, map[string]string{"id": id, "status": "pending"})
}

// pickDirectoryStatus reports one picker ticket. Unknown or expired tickets are
// 404 so a reloaded page cannot read a stale result.
func (s *Server) pickDirectoryStatus(w http.ResponseWriter, r *http.Request) {
	if !s.pickerEnabled() {
		fail(w, http.StatusNotFound, "当前模式不支持目录选择")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		fail(w, http.StatusNotFound, "目录选择请求不存在")
		return
	}
	now := time.Now()
	s.pickerMu.Lock()
	defer s.pickerMu.Unlock()
	job := s.pickerJobs[id]
	if job == nil {
		fail(w, http.StatusNotFound, "目录选择请求不存在")
		return
	}
	if job.status != "pending" && now.Sub(job.created) > pickerJobTTL {
		delete(s.pickerJobs, id)
		fail(w, http.StatusNotFound, "目录选择结果已过期")
		return
	}
	payload := map[string]string{"status": job.status}
	if job.path != "" {
		payload["path"] = job.path
	}
	if job.err != "" {
		payload["error"] = job.err
	}
	response(w, payload)
}

func (s *Server) prunePickerJobsLocked(now time.Time) {
	for id, job := range s.pickerJobs {
		if job.status != "pending" && now.Sub(job.created) > pickerJobTTL {
			delete(s.pickerJobs, id)
		}
	}
}
