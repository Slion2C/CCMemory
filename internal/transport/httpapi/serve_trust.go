package httpapi

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidateServeTrust runs before opening the Hub database: an upgrade must not
// silently issue insecure cookies for an external HTTPS deployment. It trusts
// ONLY a same-host Tailscale Serve installation, never arbitrary proxy headers.
func ValidateServeTrust(values []string, trust bool) error {
	origins, _, err := ParsePublicOrigins(values)
	if err != nil {
		return err
	}
	if trust && len(origins) == 0 {
		return fmt.Errorf("信任 Tailscale Serve 需要配置精确的 HTTPS public-origin")
	}
	for origin := range origins {
		u, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("公开来源配置无效")
		}
		if trust && (u.Scheme != "https" || loopbackHost(u.Host)) {
			return fmt.Errorf("Tailscale Serve 信任模式只允许非回环的 HTTPS public-origin")
		}
		if !trust && u.Scheme == "https" && !loopbackHost(u.Host) {
			return fmt.Errorf("外部 HTTPS public-origin 需要显式设置 --trust-tailscale-serve（或 AGENTREPO_TRUST_TAILSCALE_SERVE）")
		}
	}
	return nil
}

func loopbackHost(raw string) bool {
	host := raw
	if value, _, err := net.SplitHostPort(raw); err == nil {
		host = value
	} else {
		host = strings.Trim(raw, "[]")
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func loopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) publicHTTPSHost(raw string) bool {
	if loopbackHost(raw) {
		return false
	}
	u, err := url.Parse("https://" + raw)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	key, ok := canonicalOrigin(u)
	return ok && s.PublicOrigins[key]
}

func (s *Server) trustedServeRequest(r *http.Request) bool {
	if s.Auth == nil || !s.TrustTailscaleServe || !loopbackPeer(r) {
		return false
	}
	if raw := r.Header.Get("Origin"); raw != "" {
		// Do not let an external Host turn an explicit local HTTP Origin into
		// a trusted external request. Forwarded/X-Forwarded-Proto are ignored.
		origin, _, err := publicOrigin(raw)
		return err == nil && strings.HasPrefix(origin, "https://") && s.PublicOrigins[origin]
	}
	return s.publicHTTPSHost(r.Host)
}

func (s *Server) externalHTTPSRequest(r *http.Request) bool {
	if s.publicHTTPSHost(r.Host) {
		return true
	}
	raw := r.Header.Get("Origin")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || loopbackHost(u.Host) {
		return false
	}
	key, _, err := publicOrigin(raw)
	return err == nil && s.PublicOrigins[key]
}

func (s *Server) secureSessionCookie(r *http.Request) bool {
	return r.TLS != nil || s.trustedServeRequest(r)
}

// loginIdentity is used ONLY for rate limiting, never to authenticate or grant
// repository access. Serve strips caller identity headers before injecting its
// own. Explicit trust includes all local processes sharing the loopback host.
func (s *Server) loginIdentity(r *http.Request) string {
	if s.trustedServeRequest(r) {
		values := r.Header.Values("Tailscale-User-Login")
		if len(values) == 1 {
			value := strings.TrimSpace(values[0])
			if value != "" && len(value) <= 512 && utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl) {
				return "serve-user:" + strings.ToLower(value)
			}
		}
		return "serve-unidentified"
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		if ip := net.ParseIP(host); ip != nil {
			return "direct-peer:" + ip.String()
		}
	}
	return "direct-peer:unknown"
}
