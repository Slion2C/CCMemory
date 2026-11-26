package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	auth "agentrepo/internal/auth"
)

// remoteOnlyCookie persists the controller's own choice on this browser. It is a
// preference, not a privilege: it can only reduce what the Hub stores for the
// sessions this client controls, and it never grants access to anything.
const remoteOnlyCookie = "agentrepo_remote_only"

// clientPolicy GET lets a phone switch itself to remote-control-only without any
// UI work: one visit to /api/client-policy?remoteOnly=1 is enough, and the choice
// survives restarts. A same-origin or user-typed navigation is required so a
// foreign page cannot silently suppress someone's backups with a link.
func (s *Server) clientPolicy(w http.ResponseWriter, r *http.Request) {
	principal, _ := auth.PrincipalFrom(r.Context())
	if !principal.Authenticated {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	var remoteOnly bool
	switch r.Method {
	case http.MethodGet:
		if !sameSiteNavigation(r) {
			fail(w, http.StatusForbidden, "请求来源不匹配")
			return
		}
		// A plain GET is the read-only view of this browser's persisted choice; it
		// lets the UI render the switch without guessing from a local mirror.
		if r.URL.Query().Get("remoteOnly") == "" {
			response(w, map[string]any{"remoteOnly": remoteOnlyClient(r)})
			return
		}
		switch r.URL.Query().Get("remoteOnly") {
		case "1", "true", "yes":
			remoteOnly = true
		case "0", "false", "no":
			remoteOnly = false
		default:
			fail(w, http.StatusBadRequest, "需要 remoteOnly=1 或 remoteOnly=0")
			return
		}
	case http.MethodPost:
		var body struct {
			RemoteOnly bool `json:"remoteOnly"`
		}
		raw := http.MaxBytesReader(w, r.Body, 4<<10)
		if err := json.NewDecoder(raw).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			fail(w, http.StatusBadRequest, "请求格式无效")
			return
		}
		remoteOnly = body.RemoteOnly
	default:
		fail(w, http.StatusMethodNotAllowed, "方法不支持")
		return
	}
	value := "0"
	if remoteOnly {
		value = "1"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     remoteOnlyCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   int((365 * 24 * time.Hour).Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		// Match the login session cookie: a request through the explicitly
		// trusted same-host HTTPS proxy is as secure as direct TLS.
		Secure: s.secureSessionCookie(r),
	})
	response(w, map[string]any{"remoteOnly": remoteOnly})
}

// sameSiteNavigation reports that the request came from the address bar, a
// bookmark, or this same site, not from another origin's link.
func sameSiteNavigation(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	}
	return false
}

// remoteOnlyClient reads the persisted per-browser choice.
func remoteOnlyClient(r *http.Request) bool {
	cookie, err := r.Cookie(remoteOnlyCookie)
	if err != nil {
		return false
	}
	return cookie.Value == "1"
}
