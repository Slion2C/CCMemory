package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"agentrepo/internal/access"
	auth "agentrepo/internal/auth"
	sessions "agentrepo/internal/sessions"
)

const sessionCookie = "agentrepo_session"

func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Auth == nil || !strings.HasPrefix(r.URL.Path, "/api/") || publicRoute(r) || r.URL.Path == "/api/hub/runner/ws" {
			next.ServeHTTP(w, r)
			return
		}
		// Runner device tokens are accepted only on the blob transfer routes.
		// Everywhere else they stay unauthenticated.
		if isBlobPath(r.URL.Path) || isExecutionPath(r.URL.Path) {
			if token, ok := bearerToken(r); ok && strings.HasPrefix(token, "ard_") {
				if s.Devices == nil {
					fail(w, http.StatusNotFound, "接口不存在")
					return
				}
				device, err := s.Devices.Authenticate(r.Context(), token)
				if err != nil {
					fail(w, http.StatusUnauthorized, "设备令牌无效")
					return
				}
				principal := auth.AuthPrincipal{
					ID:            "device:" + device.ID,
					Label:         device.Name,
					AllowedRepos:  device.AllowedRepos,
					Authenticated: true,
					DeviceID:      device.ID,
				}
				next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
				return
			}
		}
		token, fromBearer := tokenFrom(r)
		principal, err := s.Auth.Authenticate(r.Context(), token)
		if err != nil {
			fail(w, http.StatusInternalServerError, "无法校验登录状态")
			return
		}
		if !principal.Authenticated {
			fail(w, http.StatusUnauthorized, "未登录")
			return
		}
		// Cookie sessions need an Origin on writes so a foreign page cannot
		// reuse the cookie. Bearer tokens are not cookies and are exempt.
		// The outer guard already rejects a mismatched Origin.
		if !fromBearer && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") == "" {
			fail(w, http.StatusForbidden, "请求来源不匹配")
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}

func isBlobPath(path string) bool {
	return path == "/api/hub/blobs" || strings.HasPrefix(path, "/api/hub/blobs/") ||
		path == "/api/hub/blob-uploads" || strings.HasPrefix(path, "/api/hub/blob-uploads/")
}

// isBlobPartUpload is the one binary request shape the JSON-only guard allows.
func isBlobPartUpload(r *http.Request) bool {
	return r.Method == http.MethodPut &&
		strings.HasPrefix(r.URL.Path, "/api/hub/blob-uploads/") &&
		strings.Contains(r.URL.Path, "/parts/")
}

func publicRoute(r *http.Request) bool {
	switch r.Method + " " + r.URL.Path {
	case "GET /api/auth/status", "POST /api/auth/login", "POST /api/hub/devices/pair":
		return true
	default:
		return false
	}
}

func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil {
		writeAuthStatus(w, "local", auth.AuthPrincipal{
			Admin: true, AllowedRepos: []string{"*"}, Authenticated: true,
		})
		return
	}
	token, _ := tokenFrom(r)
	principal, err := s.Auth.Authenticate(r.Context(), token)
	if err != nil {
		fail(w, http.StatusInternalServerError, "无法校验登录状态")
		return
	}
	if !principal.Authenticated {
		writeAuthStatus(w, "hub", auth.AuthPrincipal{AllowedRepos: []string{}})
		return
	}
	writeAuthStatus(w, "hub", principal)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil {
		fail(w, http.StatusBadRequest, "当前为本地模式，无需登录")
		return
	}
	var body struct {
		Password string `json:"password"`
		Token    string `json:"token"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	var (
		raw       string
		principal auth.AuthPrincipal
		err       error
	)
	switch {
	case strings.TrimSpace(body.Password) != "":
		raw, principal, err = s.Auth.LoginPassword(r.Context(), body.Password)
	case strings.TrimSpace(body.Token) != "":
		raw, principal, err = s.Auth.LoginToken(r.Context(), strings.TrimSpace(body.Token))
	default:
		fail(w, http.StatusBadRequest, "请填写管理口令或访问令牌")
		return
	}
	if err != nil {
		if errors.Is(err, auth.ErrLoginFailed) {
			fail(w, http.StatusUnauthorized, "登录失败")
			return
		}
		fail(w, http.StatusInternalServerError, "无法登录")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    raw,
		Path:     "/",
		Expires:  time.Now().Add(auth.SessionTTL),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeAuthStatus(w, "hub", principal)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil {
		fail(w, http.StatusBadRequest, "当前为本地模式，无需登录")
		return
	}
	token, _ := tokenFrom(r)
	if err := s.Auth.Logout(r.Context(), token); err != nil {
		fail(w, http.StatusInternalServerError, "无法退出登录")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	response(w, map[string]string{"status": "logged-out"})
}

func (s *Server) issueToken(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var body struct {
		Label        string   `json:"label"`
		AllowedRepos []string `json:"allowedRepos"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	raw, expires, repos, err := s.Auth.IssueToken(r.Context(), body.Label, body.AllowedRepos)
	if err != nil {
		writeHubError(w, err)
		return
	}
	response(w, map[string]any{
		"token":        raw,
		"allowedRepos": repos,
		"expiresAt":    expires.UTC(),
	})
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (auth.AuthPrincipal, bool) {
	if s.Auth == nil {
		fail(w, http.StatusNotFound, "接口不存在")
		return auth.AuthPrincipal{}, false
	}
	principal, ok := auth.PrincipalFrom(r.Context())
	if !ok || !principal.Authenticated {
		fail(w, http.StatusUnauthorized, "未登录")
		return auth.AuthPrincipal{}, false
	}
	if !principal.Admin {
		fail(w, http.StatusForbidden, auth.ErrNotAdmin.Error())
		return auth.AuthPrincipal{}, false
	}
	return principal, true
}

func (s *Server) scope(r *http.Request) ([]string, bool) {
	if s.Auth == nil {
		return nil, false
	}
	principal, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		return nil, false
	}
	return principal.AllowedRepos, true
}

func (s *Server) lookupSession(r *http.Request, key string) (sessions.Session, bool, error) {
	repos, limited := s.scope(r)
	if authorizer, ok := s.Sessions.(SessionAuthorizer); limited && ok {
		return authorizer.Authorize(repos, key)
	}
	item, ok, err := s.directory().Get(key)
	if !limited {
		return item, ok, err
	}
	if err != nil || !ok {
		return access.Decide(repos, item, ok, err)
	}
	items, _, listErr := s.directory().List()
	if listErr != nil {
		return sessions.Session{}, false, listErr
	}
	return access.Decide(repos, item, ok, nil, items)
}

func denyRepo(w http.ResponseWriter) {
	fail(w, http.StatusForbidden, auth.ErrForbidden.Error())
}

func writeAuthStatus(w http.ResponseWriter, mode string, principal auth.AuthPrincipal) {
	repos := principal.AllowedRepos
	if repos == nil {
		repos = []string{}
	}
	response(w, map[string]any{
		"mode":          mode,
		"authenticated": principal.Authenticated,
		"admin":         principal.Admin,
		"allowedRepos":  repos,
	})
}

func tokenFrom(r *http.Request) (string, bool) {
	if token, ok := bearerToken(r); ok {
		return token, true
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	return cookie.Value, false
}

func bearerToken(r *http.Request) (string, bool) {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(header[len(prefix):])
	if token == "" {
		return "", false
	}
	return token, true
}
