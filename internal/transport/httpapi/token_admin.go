package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"agentrepo/internal/auth"
	"agentrepo/internal/sessions"
)

var errGrant = errors.New("请选择明确的稳定仓库范围；全部仓库需要额外确认")

// Credential request errors are deliberately static: decoder errors can include
// user-controlled field names. Never echo even an accidental token-as-key.
func readAuthJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		fail(w, http.StatusBadRequest, "认证请求 JSON 无效")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		fail(w, http.StatusBadRequest, "认证请求 JSON 无效")
		return false
	}
	return true
}

// validateNewGrant applies ONLY to newly issued public grants. Existing device
// grants/legacy read aliases retain their previous interpretation; a new API
// request must never turn a display label into a broader authorization.
func (s *Server) validateNewGrant(repos []string, confirmAll bool) ([]string, error) {
	normalized, err := auth.NormalizeRepos(repos)
	if err != nil {
		return nil, errGrant
	}
	if auth.FullAccess(normalized) {
		if !confirmAll {
			return nil, errGrant
		}
		return normalized, nil
	}
	items, _, err := s.directory().List()
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool)
	for _, item := range items {
		known[item.RepoKey] = true
	}
	if directory, ok := s.Sessions.(RepositoryDirectory); ok {
		rows, err := directory.RepositoriesFor(items)
		if err != nil {
			return nil, err
		}
		for _, repo := range rows {
			known[repo.RepoKey] = true
		}
	}
	for _, key := range normalized {
		stable := strings.HasPrefix(key, "git:") || strings.HasPrefix(key, "local:")
		if stable && known[key] {
			// Use the already-derived stable key verbatim. Re-normalizing a key
			// as HTTPS would incorrectly drop a valid SSH port 443 or a repeated
			// .git suffix inherited from the original remote's product semantics.
			continue
		}
		if !strings.HasPrefix(key, "git:") || !canonicalBootstrapGrant(key) {
			return nil, errGrant
		}
	}
	return normalized, nil
}

func canonicalBootstrapGrant(key string) bool {
	raw := strings.TrimPrefix(key, "git:")
	u, err := url.Parse("https://" + raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if port := u.Port(); port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return false
		}
	}
	// Stable keys omit the source scheme. Pick a validation scheme whose
	// default cannot consume an explicitly supplied 443 (valid for SSH remotes).
	scheme := "https://"
	if u.Port() == "443" {
		scheme = "ssh://"
	}
	return sessions.NormalizeRemoteURL(scheme+raw) == key
}

func writeGrantError(w http.ResponseWriter, err error) {
	if errors.Is(err, errGrant) {
		fail(w, http.StatusBadRequest, errGrant.Error())
		return
	}
	fail(w, http.StatusInternalServerError, "无法校验仓库范围")
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 100 {
			fail(w, http.StatusBadRequest, "令牌分页参数无效")
			return
		}
		limit = value
	}
	page, err := s.Auth.ListAccessTokens(r.Context(), r.URL.Query().Get("cursor"), limit)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidTokenPage) {
			fail(w, http.StatusBadRequest, "令牌分页参数无效")
		} else {
			fail(w, http.StatusInternalServerError, "无法读取访问令牌")
		}
		return
	}
	response(w, page)
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if err := s.Auth.RevokeAccessToken(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, auth.ErrTokenNotFound) {
			fail(w, http.StatusNotFound, "访问令牌不存在")
		} else {
			fail(w, http.StatusInternalServerError, "无法撤销访问令牌")
		}
		return
	}
	response(w, map[string]string{"status": "revoked"})
}
