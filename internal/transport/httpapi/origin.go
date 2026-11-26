package httpapi

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ParsePublicOrigins checks hub-mode origins such as https://hub.example.com.
// origins is keyed by scheme://hostname:port with the default port filled in.
// hosts is every Host header those origins may send, plus the hostname with
// and without a default port. An empty input is valid and returns nil maps.
func ParsePublicOrigins(values []string) (origins map[string]bool, hosts map[string]bool, err error) {
	if len(values) == 0 {
		return nil, nil, nil
	}
	origins = map[string]bool{}
	hosts = map[string]bool{}
	for _, raw := range values {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		key, hostKeys, parseErr := publicOrigin(raw)
		if parseErr != nil {
			return nil, nil, parseErr
		}
		origins[key] = true
		for _, host := range hostKeys {
			hosts[host] = true
		}
	}
	if len(origins) == 0 {
		return nil, nil, nil
	}
	return origins, hosts, nil
}

func publicOrigin(raw string) (string, []string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", nil, fmt.Errorf("无效的公开来源")
	}
	if u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", nil, fmt.Errorf("无效的公开来源")
	}
	name := strings.ToLower(u.Hostname())
	if name == "" || strings.Contains(name, "*") {
		return "", nil, fmt.Errorf("无效的公开来源")
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	if _, err := net.LookupPort("tcp", port); err != nil {
		return "", nil, fmt.Errorf("无效的公开来源")
	}
	key := u.Scheme + "://" + net.JoinHostPort(name, port)
	hosts := []string{strings.ToLower(u.Host)}
	withPort := net.JoinHostPort(name, port)
	if withPort != hosts[0] {
		hosts = append(hosts, withPort)
	}
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		if name != hosts[0] {
			hosts = append(hosts, name)
		}
	}
	return key, hosts, nil
}

// originAllowed reports whether a browser Origin may call this server.
// Local mode leaves PublicOrigins empty, so only http from the same Host passes.
// Hub mode also accepts a configured public origin when a TLS proxy rewrites
// Host to the loopback address the process actually bound, and the embedded
// tailnet domain when this process terminates HTTPS itself.
func (s *Server) originAllowed(reqHost, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.Scheme == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	if key, ok := canonicalOrigin(u); ok && s.PublicOrigins[key] {
		return true
	}
	if s.tailnetOrigin(u) {
		return true
	}
	if u.Scheme == "http" {
		// The embedded node only serves HTTPS, so a plain-http Origin naming its
		// certificate domain must not pass the same-host rule.
		if s.tailnetDomainAllowed(u.Hostname()) {
			return false
		}
		return strings.EqualFold(u.Host, reqHost)
	}
	return false
}

// tailnetOrigin accepts only the embedded node's own certificate domain over
// HTTPS on the default port. Any other name still needs an explicit origin.
func (s *Server) tailnetOrigin(u *url.URL) bool {
	if u.Scheme != "https" || !s.hasTailnetDomains() {
		return false
	}
	name := strings.ToLower(u.Hostname())
	if name == "" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	return s.tailnetDomainAllowed(name)
}

func canonicalOrigin(u *url.URL) (string, bool) {
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	name := strings.ToLower(u.Hostname())
	if name == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(name, port), true
}
