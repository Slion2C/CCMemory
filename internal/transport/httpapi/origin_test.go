package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParsePublicOrigins(t *testing.T) {
	origins, hosts, err := ParsePublicOrigins([]string{
		"https://hub.example.com",
		" https://alt.example.com:8443 ",
		"",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !origins["https://hub.example.com:443"] || !origins["https://alt.example.com:8443"] {
		t.Fatalf("origins = %#v", origins)
	}
	for _, host := range []string{"hub.example.com", "hub.example.com:443", "alt.example.com:8443"} {
		if !hosts[host] {
			t.Fatalf("hosts = %#v missing %s", hosts, host)
		}
	}
	if hosts["alt.example.com"] {
		t.Fatalf("non-default port must not allow a bare host: %#v", hosts)
	}
	for _, raw := range []string{"https://user:pass@hub.example.com", "https://hub.example.com/app", "ftp://hub.example.com", "https://*.example.com", "*"} {
		if _, _, err := ParsePublicOrigins([]string{raw}); err == nil || !strings.Contains(err.Error(), "公开来源") {
			t.Fatalf("origin %q err = %v", raw, err)
		}
	}
}

func TestHubPublicOriginAllowsProxyAndExternalHost(t *testing.T) {
	srv, _, _, _, _ := newHubServer(t)
	origins, hosts, err := ParsePublicOrigins([]string{"https://hub.example.com", "https://alt.example.com:8443"})
	if err != nil {
		t.Fatal(err)
	}
	srv.PublicOrigins = origins
	srv.TrustTailscaleServe = true
	for host := range hosts {
		srv.AllowedHosts[host] = true
	}

	// Explicitly trusted Serve traffic arrives from a loopback TCP peer. The
	// proxy may rewrite Host to loopback while the browser Origin stays https.
	const proxyPeer = "127.0.0.1:45123"
	proxied := callHost(t, srv, http.MethodPost, "/api/auth/login", "127.0.0.1:7433", "https://hub.example.com", `{"password":"nope"}`, proxyPeer)
	if proxied.Code != http.StatusUnauthorized {
		t.Fatalf("proxied login = %d %s", proxied.Code, proxied.Body.String())
	}
	external := callHost(t, srv, http.MethodGet, "/api/auth/status", "hub.example.com", "https://hub.example.com", "", proxyPeer)
	if external.Code != http.StatusOK || !strings.Contains(external.Body.String(), `"mode":"hub"`) {
		t.Fatalf("external status = %d %s", external.Code, external.Body.String())
	}
	alt := callHost(t, srv, http.MethodGet, "/api/auth/status", "alt.example.com:8443", "https://alt.example.com:8443", "", proxyPeer)
	if alt.Code != http.StatusOK {
		t.Fatalf("alt status = %d %s", alt.Code, alt.Body.String())
	}

	foreignOrigin := callHost(t, srv, http.MethodGet, "/api/auth/status", "hub.example.com", "https://evil.example", "", proxyPeer)
	if foreignOrigin.Code != http.StatusForbidden {
		t.Fatalf("foreign origin = %d %s", foreignOrigin.Code, foreignOrigin.Body.String())
	}
	foreignHost := callHost(t, srv, http.MethodGet, "/api/auth/status", "evil.example", "https://hub.example.com", "", proxyPeer)
	if foreignHost.Code != http.StatusForbidden {
		t.Fatalf("foreign host = %d %s", foreignHost.Code, foreignHost.Body.String())
	}
}

func TestLocalModeStillRejectsExternalOrigin(t *testing.T) {
	srv := testServer(t, t.TempDir())
	origins, hosts, err := ParsePublicOrigins([]string{"https://hub.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	// Installing the hub list on a local server is not what mode.Run does.
	// This case pins the guard itself: with no PublicOrigins, https and a
	// non-loopback Host stay forbidden.
	if origins["https://hub.example.com:443"] && hosts["hub.example.com"] {
		https := callHost(t, srv, http.MethodPost, "/api/refresh", "127.0.0.1:7433", "https://hub.example.com", "{}")
		if https.Code != http.StatusForbidden {
			t.Fatalf("local https origin = %d %s", https.Code, https.Body.String())
		}
		external := callHost(t, srv, http.MethodGet, "/api/sessions", "hub.example.com", "", "")
		if external.Code != http.StatusForbidden {
			t.Fatalf("local external host = %d %s", external.Code, external.Body.String())
		}
	}
	same := callHost(t, srv, http.MethodPost, "/api/refresh", "127.0.0.1:7433", "http://127.0.0.1:7433", "{}")
	if same.Code != http.StatusOK {
		t.Fatalf("local same origin = %d %s", same.Code, same.Body.String())
	}
}

// The Hub installs the embedded node's certificate domain after the loopback
// listener is already serving requests, so AddTailnetDomain races every request
// that reads the host/origin allow-lists. This test drives both sides hard; with
// -race it catches the fatal concurrent map read/write, and without it pins the
// normalization (trim, lower-case, trailing root dot) and matching behaviour.
func TestAddTailnetDomainConcurrentWithOriginReads(t *testing.T) {
	const domain = "mibook-embed.tail8a7068.ts.net"
	srv := &Server{AllowedHosts: Hosts("7434")}
	// Reads must observe the domain once it is installed, whatever spelling the
	// browser used.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if !srv.hostAllowed("127.0.0.1:7434") {
					t.Errorf("loopback host stopped matching during AddTailnetDomain")
					return
				}
				if !srv.originAllowed("127.0.0.1:7434", "http://127.0.0.1:7434") {
					t.Errorf("same-origin http stopped matching during AddTailnetDomain")
					return
				}
				// Before the domain lands these are false; afterwards true.
				_ = srv.originAllowed("127.0.0.1:7434", "https://MIBOOK-EMBED.tail8a7068.ts.net")
				_ = srv.originAllowed("127.0.0.1:7434", "http://"+domain)
				_ = srv.tailnetDomainAllowed("MiBook-Embed.Tail8A7068.ts.net.")
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				srv.AddTailnetDomain("  MIBOOK-Embed.Tail8A7068.ts.net. ")
			}
		}()
	}
	// Wait for the writers first, then stop the readers: AddTailnetDomain must
	// not be called after the reads stop (that would hide the race).
	deadline := time.Now().Add(5 * time.Second)
	for !srv.tailnetDomainAllowed(domain) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()

	if !srv.tailnetDomainAllowed(domain) {
		t.Fatal("normalized domain was not installed")
	}
	if !srv.hostAllowed("MiBook-Embed.Tail8A7068.ts.net") {
		t.Fatal("domain Host header was not allowed")
	}
	if !srv.hostAllowed(domain + ":443") {
		t.Fatal("domain:443 Host header was not allowed")
	}
	if !srv.originAllowed("127.0.0.1:7434", "https://MIBOOK-EMBED.tail8a7068.ts.net./") {
		t.Fatal("normalized tailnet HTTPS origin was not accepted")
	}
	if srv.originAllowed("127.0.0.1:7434", "https://other.tail8a7068.ts.net") {
		t.Fatal("an unlisted tailnet domain reached the origin allow-list")
	}
	// A plain-http Origin naming the certificate domain must stay rejected.
	if srv.originAllowed("127.0.0.1:7434", "http://"+domain) {
		t.Fatal("plain http origin on the certificate domain was accepted")
	}
	// Adding the same domain again is a no-op, and an empty input is ignored.
	srv.AddTailnetDomain(domain)
	srv.AddTailnetDomain("   ")
	if !srv.hostAllowed(domain + ":443") {
		t.Fatal("repeat AddTailnetDomain dropped the host entry")
	}
}

func callHost(t *testing.T, srv *Server, method, path, host, origin, body string, peer ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = host
	if len(peer) != 0 {
		req.RemoteAddr = peer[0]
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Content-Type", "application/json")
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}
