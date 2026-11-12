package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	auth "agentrepo/internal/auth"
	sessions "agentrepo/internal/sessions"
)

// sessionStream is the local live view of one native transcript: one backlog
// frame with the newest window, then append frames as the Agent writes, and a
// reset frame when the file is rewritten. The terminal remains the source of
// truth; this endpoint never writes the transcript and never starts a second
// Agent session.
func (s *Server) sessionStream(w http.ResponseWriter, r *http.Request) {
	if s.Streams == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	session, found, err := s.lookupSession(r, r.PathValue("key"))
	if errors.Is(err, auth.ErrForbidden) {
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
	tail := int64(0)
	if query := r.URL.Query().Get("tail"); query != "" {
		value, err := strconv.ParseInt(query, 10, 64)
		if err != nil || value < 0 {
			fail(w, http.StatusBadRequest, "流窗口大小无效")
			return
		}
		tail = value
	}
	guard, err := s.startStreamAuthorization(r, nil)
	if err != nil {
		fail(w, http.StatusUnauthorized, "登录状态已失效")
		return
	}
	defer guard.Stop()
	stream, err := s.Streams.OpenStream(session, tail)
	if err != nil {
		if errors.Is(err, sessions.ErrStaleCursor) {
			fail(w, http.StatusConflict, "会话文件已变化，请重新打开会话")
			return
		}
		fail(w, http.StatusConflict, "无法打开会话流："+err.Error())
		return
	}
	defer stream.Close()

	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	guard.OnRevoke(func() { _ = controller.SetWriteDeadline(time.Now()) })
	output := &streamResponseWriter{ResponseWriter: w, ctx: guard.Context()}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "SSE 不受支持")
		return
	}
	if _, err := fmt.Fprint(output, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	write := func(frame sessions.StreamFrame) bool {
		if !guard.Check() {
			return false
		}
		body, err := json.Marshal(frame)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(output, "event: %s\ndata: %s\n\n", frame.Event, body); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	for {
		frame, ready, err := stream.Next(guard.Context())
		if err != nil {
			return
		}
		if !ready {
			if _, err := fmt.Fprint(output, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
			continue
		}
		if !write(frame) {
			return
		}
	}
}
