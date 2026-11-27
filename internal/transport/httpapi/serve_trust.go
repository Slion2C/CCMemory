package httpapi

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// TailnetTransport is the embedded-node transport description. The Hub serves a
// second HTTPS listener inside the tailnet from the embedded node, so it needs no
// certificate files and no same-host proxy trust.
type TailnetTransport struct {
	Enabled bool
}

// ValidateTransportConfig runs before opening the Hub database. It enforces
// one explicit transport mode: loopback HTTP, native TLS, a same-host
// HTTPS reverse proxy, or an embedded tailnet node. It never trusts arbitrary
// forwarding headers.
func ValidateTransportConfig(listenHost, certFile, keyFile string, trust bool, values []string, tailnet ...TailnetTransport) error {
	tailnetMode := len(tailnet) > 0 && tailnet[0].Enabled
	host := strings.TrimSpace(listenHost)
	if host == "" {
		host = "127.0.0.1"
	}
	if !strings.EqualFold(host, "localhost") && net.ParseIP(host) == nil {
		return fmt.Errorf("监听地址必须是 IP 或 localhost")
	}
	certFile, keyFile = strings.TrimSpace(certFile), strings.TrimSpace(keyFile)
	if (certFile == "") != (keyFile == "") {
		return fmt.Errorf("--tls-cert 与 --tls-key 必须同时配置")
	}
	loopback := loopbackHost(host)
	hasTLS := certFile != "" && keyFile != ""
	origins, _, err := ParsePublicOrigins(values)
	if err != nil {
		return err
	}

	// The embedded node terminates TLS itself on the tailnet listener. Pairing it
	// with file certificates or proxy trust would create two conflicting claims
	// about who terminates HTTPS.
	if tailnetMode {
		if hasTLS {
			return fmt.Errorf("--tailnet 与 --tls-cert/--tls-key 不能同时使用")
		}
		if trust {
			return fmt.Errorf("--tailnet 与 --trust-same-host-proxy 不能同时使用")
		}
		if !loopback {
			return fmt.Errorf("--tailnet 只能配合回环监听；tailnet 入口由内置节点单独提供")
		}
		for origin := range origins {
			if u, err := url.Parse(origin); err != nil || u.Scheme != "https" || loopbackHost(u.Host) {
				return fmt.Errorf("--tailnet 的 public-origin 只能是非回环 HTTPS 地址")
			}
		}
		return nil
	}

	if trust && !loopback {
		return fmt.Errorf("同机反向代理信任只能配合回环监听使用")
	}
	if trust && hasTLS {
		return fmt.Errorf("原生 TLS 与同机反向代理信任不能同时启用")
	}
	if !loopback && !hasTLS {
		return fmt.Errorf("非回环监听必须配置 --tls-cert 与 --tls-key")
	}
	if !loopback && len(origins) == 0 {
		return fmt.Errorf("非回环监听必须配置精确的 HTTPS public-origin")
	}
	for origin := range origins {
		u, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("公开来源配置无效")
		}
		if !loopback && loopbackHost(u.Host) {
			return fmt.Errorf("非回环监听不能使用回环 public-origin")
		}
	}
	if loopback && !hasTLS && len(origins) > 0 && !trust {
		return fmt.Errorf("外部 public-origin 需要显式设置 --trust-same-host-proxy（或旧参数 --trust-tailscale-serve）")
	}
	if loopback && hasTLS && len(origins) > 0 {
		return fmt.Errorf("回环原生 TLS 不支持外部 public-origin；请使用同机代理或非回环 TLS")
	}

	if hasTLS {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return fmt.Errorf("无法加载 TLS 证书或私钥：%w", err)
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return fmt.Errorf("无法解析 TLS 证书：%w", err)
		}
		now := time.Now()
		if now.Before(leaf.NotBefore) {
			return fmt.Errorf("TLS 证书尚未生效")
		}
		if now.After(leaf.NotAfter) {
			return fmt.Errorf("TLS 证书已过期")
		}
		for origin := range origins {
			u, err := url.Parse(origin)
			if err != nil {
				return fmt.Errorf("公开来源配置无效")
			}
			if err := leaf.VerifyHostname(u.Hostname()); err != nil {
				return fmt.Errorf("TLS 证书不包含 public-origin 主机 %s", u.Hostname())
			}
		}
	}

	if trust && len(origins) == 0 {
		return fmt.Errorf("同机反向代理信任需要配置精确的 HTTPS public-origin")
	}
	for origin := range origins {
		u, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("公开来源配置无效")
		}
		if trust && (u.Scheme != "https" || loopbackHost(u.Host)) {
			return fmt.Errorf("同机反向代理信任只允许非回环的 HTTPS public-origin")
		}
		if hasTLS && !trust && u.Scheme != "https" {
			return fmt.Errorf("原生 TLS 只允许 HTTPS public-origin")
		}
	}
	return nil
}

// ValidateServeTrust preserves the old caller contract while routing through
// the explicit transport validator.
func ValidateServeTrust(values []string, trust bool) error {
	return ValidateTransportConfig("127.0.0.1", "", "", trust, values)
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
