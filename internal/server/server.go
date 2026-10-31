// Package server exposes the local AgentRepo HTTP API and static web UI.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
)

// Server wires the read-only session catalog to the local HTTP surface.
//
// Metadata arrives with a later ticket; Terminal is the launch registry.
type Server struct {
	Catalog      *sessions.Catalog
	Terminal     *terminal.Manager
	Assets       fs.FS
	AllowedHosts map[string]bool
}

// terminalScope states exactly what the launch registry protects.
const terminalScope = "仅管理 AgentRepo 打开的原生终端；不接管外部已启动的终端"

// Hosts builds the loopback Host allow-list for the port actually bound.
func Hosts(port string) map[string]bool {
	return map[string]bool{
		fmt.Sprintf("127.0.0.1:%s", port): true,
		fmt.Sprintf("localhost:%s", port): true,
	}
}

// Handler returns the complete HTTP handler, including the local-access and
// JSON-only request guards.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sessions", s.listSessions)
	mux.HandleFunc("GET /api/sessions/{key}/history", s.history)
	mux.HandleFunc("POST /api/refresh", s.refresh)
	mux.HandleFunc("POST /api/sessions/{key}/open", s.openSession)
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, "接口不存在")
	})
	if s.Assets != nil {
		mux.Handle("/", http.FileServer(http.FS(s.Assets)))
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			fail(w, http.StatusInternalServerError, "网页资源未打包")
		})
	}
	return s.guard(mux)
}

// guard enforces the local-only security boundary before any route runs.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		// xterm requires per-terminal inline styles; scripts stay same-origin.
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; "+
				"base-uri 'none'; form-action 'self'")
		w.Header().Set("Cache-Control", "no-store")

		if !s.AllowedHosts[strings.ToLower(r.Host)] {
			fail(w, http.StatusForbidden, "仅允许本机地址访问")
			return
		}
		// Reject anything a browser marks as cross-site or same-site. Only
		// same-origin calls (and non-browser clients without the header) pass.
		switch r.Header.Get("Sec-Fetch-Site") {
		case "", "same-origin", "none":
		default:
			fail(w, http.StatusForbidden, "不接受跨站请求")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Scheme != "http" || !strings.EqualFold(u.Host, r.Host) {
				fail(w, http.StatusForbidden, "请求来源不匹配")
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead &&
			!strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			fail(w, http.StatusUnsupportedMediaType, "请使用 JSON 请求")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	items := s.Catalog.List()
	if items == nil {
		items = []sessions.Session{}
	}
	response(w, map[string]any{"sessions": items})
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	// The request body is optional JSON; only the Content-Type guard matters
	// for this write endpoint.
	_, warnings := s.Catalog.Refresh()
	if warnings == nil {
		warnings = []string{}
	}
	response(w, map[string]any{"warnings": warnings})
}

// openSession resumes one native session in its original working directory.
// Validation failures the user can fix are HTTP 409 with a readable Chinese
// message; the launch itself is returned immediately in the opening state.
func (s *Server) openSession(w http.ResponseWriter, r *http.Request) {
	if s.Terminal == nil {
		fail(w, http.StatusInternalServerError, "终端功能未启用")
		return
	}
	session, ok := s.Catalog.Get(r.PathValue("key"))
	if !ok {
		fail(w, http.StatusConflict, "会话不存在或已从目录移除，请刷新后重试")
		return
	}
	launch, err := s.Terminal.Launch(session.Key, session.Agent, session.ID, session.CWD, session.Home)
	if err != nil {
		if message, ok := terminal.UserMessage(err); ok {
			fail(w, http.StatusConflict, message)
			return
		}
		fail(w, http.StatusInternalServerError, fmt.Sprintf("无法打开原生终端：%v", err))
		return
	}
	response(w, launch)
}

// status reports the scanned roots and every managed launch, including the
// worker-written error text the UI displays.
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	roots := []map[string]string{}
	for _, root := range s.Catalog.Roots {
		roots = append(roots, map[string]string{"agent": root.Agent, "home": root.Home})
	}
	launches := []terminal.Launch{}
	if s.Terminal != nil {
		launches = s.Terminal.States()
	}
	response(w, map[string]any{
		"roots":         roots,
		"launches":      launches,
		"time":          time.Now().UTC(),
		"terminalScope": terminalScope,
	})
}

// history serves one page of a session, newest first. before is the byte
// cursor of the previous page; omitting it starts at the newest page.
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	session, ok := s.Catalog.Get(r.PathValue("key"))
	if !ok {
		fail(w, http.StatusNotFound, "找不到会话，请刷新目录")
		return
	}
	before := int64(0)
	if query := r.URL.Query().Get("before"); query != "" {
		value, err := strconv.ParseInt(query, 10, 64)
		if err != nil || value < 0 {
			fail(w, http.StatusBadRequest, "历史游标无效")
			return
		}
		before = value
	}

	history, err := sessions.ReadHistory(session, before)
	switch {
	case err == nil:
		response(w, history)
	case errors.Is(err, sessions.ErrStaleCursor):
		fail(w, http.StatusConflict, "历史游标已失效，请重新打开会话")
	case errors.Is(err, os.ErrNotExist):
		fail(w, http.StatusConflict, "会话文件已不存在，请刷新目录")
	default:
		fail(w, http.StatusInternalServerError, "无法读取会话历史")
	}
}

func response(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
