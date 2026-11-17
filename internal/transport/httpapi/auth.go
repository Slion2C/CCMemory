package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
		// Runner device tokens are accepted only on the blob transfer,
		// execution/protocol and handoff device routes. Everywhere else they
		// stay unauthenticated.
		if isBlobPath(r.URL.Path) || isExecutionPath(r.URL.Path) || isHandoffDevicePath(r) {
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

// Prompt images are the only raw-body write under the session API. The suffix
// is exact so the JSON materialize route stays on the JSON-only path.
func isPromptAttachmentUpload(r *http.Request) bool {
	return r.Method == http.MethodPost &&
		strings.HasPrefix(r.URL.Path, "/api/hub/sessions/") &&
		strings.HasSuffix(r.URL.Path, "/attachments")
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
	limiter, limitErr := s.loginLimit()
	if limitErr != nil {
		fail(w, http.StatusInternalServerError, "登录暂不可用")
		return
	}
	factor := "invalid"
	finish, retry := limiter.reserve(s.loginIdentity(r), func() string { return factor })
	if finish == nil {
		seconds := int((retry + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		fail(w, http.StatusTooManyRequests, "登录尝试过多，请稍后重试")
		return
	}
	success, countFailure := false, true
	defer func() { finish(success, countFailure) }()
	var body struct {
		Password string `json:"password"`
		Token    string `json:"token"`
	}
	if !readAuthJSON(w, r, &body) {
		return
	}
	var (
		raw       string
		principal auth.AuthPrincipal
		err       error
	)
	hasPassword, hasToken := strings.TrimSpace(body.Password) != "", strings.TrimSpace(body.Token) != ""
	if hasPassword == hasToken {
		fail(w, http.StatusBadRequest, "请只填写管理口令或访问令牌中的一种")
		return
	}
	if hasPassword {
		factor = "password"
		raw, principal, err = s.Auth.LoginPassword(r.Context(), body.Password)
	} else {
		factor = "token"
		raw, principal, err = s.Auth.LoginToken(r.Context(), strings.TrimSpace(body.Token))
	}
	if err != nil {
		if errors.Is(err, auth.ErrLoginFailed) {
			fail(w, http.StatusUnauthorized, "登录失败")
			return
		}
		countFailure = false
		fail(w, http.StatusInternalServerError, "无法登录")
		return
	}
	if principal.ExpiresAt.IsZero() {
		countFailure = false
		fail(w, http.StatusInternalServerError, "无法确认登录期限")
		return
	}
	success, countFailure = true, false
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    raw,
		Path:     "/",
		Expires:  principal.ExpiresAt,
		Secure:   s.secureSessionCookie(r),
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
		Expires:  time.Unix(1, 0),
		Secure:   s.secureSessionCookie(r),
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
		Label           string   `json:"label"`
		AllowedRepos    []string `json:"allowedRepos"`
		ConfirmAllRepos bool     `json:"confirmAllRepos"`
	}
	if !readAuthJSON(w, r, &body) {
		return
	}
	repos, err := s.validateNewGrant(body.AllowedRepos, body.ConfirmAllRepos)
	if err != nil {
		writeGrantError(w, err)
		return
	}
	if !utf8.ValidString(body.Label) || utf8.RuneCountInString(strings.TrimSpace(body.Label)) > 80 || strings.IndexFunc(body.Label, unicode.IsControl) >= 0 {
		fail(w, http.StatusBadRequest, "访问令牌名称无效")
		return
	}
	issued, err := s.Auth.IssueAccessToken(r.Context(), body.Label, repos)
	if err != nil {
		// No store details, hashes or user-supplied labels in diagnostics.
		fail(w, http.StatusInternalServerError, "无法签发访问令牌")
		return
	}
	metadata := issued.Metadata
	response(w, map[string]any{
		"token":        issued.Token,
		"id":           metadata.ID,
		"label":        metadata.Label,
		"allowedRepos": metadata.AllowedRepos,
		"createdAt":    metadata.CreatedAt,
		"expiresAt":    metadata.ExpiresAt,
		"status":       metadata.Status,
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
