package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/auth"
	wire "agentrepo/internal/protocol/terminal"
	"github.com/coder/websocket"
)

// Source-only tests: neither these handshakes nor any other checks were run.
func TestBrowserSocketOriginOptionsRequireExactServeTrust(t *testing.T) {
	a, _, cookie, principal := streamAuthFixture(t)
	origins, _, err := ParsePublicOrigins([]string{"https://hub.example"})
	if err != nil {
		t.Fatal(err)
	}
	newRequest := func() *http.Request {
		r := streamRequest(principal, cookie, false)
		r.Host = "127.0.0.1:7433"
		r.RemoteAddr = "127.0.0.1:51234"
		r.Header.Set("Origin", "https://hub.example")
		return r
	}
	s := &Server{Auth: a, PublicOrigins: origins, TrustTailscaleServe: true}
	options := s.browserSocketOptions(newRequest())
	if options == nil || options.InsecureSkipVerify || len(options.OriginPatterns) != 1 || options.OriginPatterns[0] != "hub.example" {
		t.Fatal("trusted rewritten Host did not preserve exact WebSocket origin verification")
	}
	for _, other := range []string{"evil.example", "sub.hub.example", "hub.example.evil", "hub.example:8443"} {
		if match, err := path.Match(options.OriginPatterns[0], other); err != nil || match {
			t.Fatal("configured socket pattern matched another host")
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*Server, *http.Request)
	}{
		{name: "no proxy trust", mutate: func(s *Server, r *http.Request) { s.TrustTailscaleServe = false }},
		{name: "local mode", mutate: func(s *Server, r *http.Request) { s.Auth = nil }},
		{name: "nonlocal peer", mutate: func(s *Server, r *http.Request) { r.RemoteAddr = "203.0.113.5:51234" }},
		{name: "mismatched origin", mutate: func(s *Server, r *http.Request) { r.Header.Set("Origin", "https://evil.example") }},
		{name: "HTTP origin", mutate: func(s *Server, r *http.Request) { r.Header.Set("Origin", "http://hub.example") }},
		{name: "origin path", mutate: func(s *Server, r *http.Request) { r.Header.Set("Origin", "https://hub.example/") }},
		{name: "origin credentials", mutate: func(s *Server, r *http.Request) { r.Header.Set("Origin", "https://user@hub.example") }},
		{name: "origin whitespace", mutate: func(s *Server, r *http.Request) { r.Header.Set("Origin", " https://hub.example") }},
		{name: "no origin", mutate: func(s *Server, r *http.Request) { r.Header.Del("Origin") }},
		{name: "duplicate origin", mutate: func(s *Server, r *http.Request) { r.Header.Add("Origin", "https://hub.example") }},
		{name: "device relay", mutate: func(s *Server, r *http.Request) {
			p := principal
			p.DeviceID = "runner-device"
			*r = *r.WithContext(auth.WithPrincipal(r.Context(), p))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := &Server{Auth: a, PublicOrigins: origins, TrustTailscaleServe: true}
			r := newRequest()
			test.mutate(server, r)
			if server.browserSocketOptions(r) != nil {
				t.Fatal("untrusted socket request received an external origin exception")
			}
		})
	}
}

func TestServeSocketOriginPatternEscapesIPv6Authority(t *testing.T) {
	a, _, cookie, principal := streamAuthFixture(t)
	origins, _, err := ParsePublicOrigins([]string{"https://[2001:db8::10]:8443"})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Auth: a, PublicOrigins: origins, TrustTailscaleServe: true}
	r := streamRequest(principal, cookie, false)
	r.Host = "127.0.0.1:7433"
	r.RemoteAddr = "127.0.0.1:51234"
	r.Header.Set("Origin", "https://[2001:db8::10]:8443")
	options := s.browserSocketOptions(r)
	if options == nil || options.InsecureSkipVerify || len(options.OriginPatterns) != 1 {
		t.Fatal("missing exact IPv6 authority pattern")
	}
	match, err := path.Match(options.OriginPatterns[0], "[2001:db8::10]:8443")
	if err != nil || !match {
		t.Fatal("IPv6 literal was treated as a pattern character class")
	}
	if match, _ := path.Match(options.OriginPatterns[0], "2:8443"); match {
		t.Fatal("IPv6 origin exception matched another authority")
	}
}

func TestTrustedServeRewrittenHostBrowserWebSocketHandshake(t *testing.T) {
	a, _, cookie, principal := streamAuthFixture(t)
	origins, _, err := ParsePublicOrigins([]string{"https://hub.example"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s := &Server{Auth: a, PublicOrigins: origins, TrustTailscaleServe: true}
	workerDone := make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(workerDone)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_ = conn.Write(ctx, websocket.MessageText, wire.EncodeModeFrame(false, false))
		_, _, _ = conn.Read(ctx)
	}))
	defer worker.Close()
	proxyDone := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(proxyDone)
		// Model Serve's loopback backend Host while retaining browser HTTPS Origin.
		r.Host = "127.0.0.1:7433"
		r = r.WithContext(auth.WithPrincipal(r.Context(), principal))
		upstream, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(worker.URL, "http"), nil)
		if err != nil {
			return
		}
		defer upstream.CloseNow()
		s.proxyBrowser(w, r, upstream)
	}))
	defer proxy.Close()
	headers := http.Header{
		"Cookie": []string{(&http.Cookie{Name: sessionCookie, Value: cookie}).String()},
		"Origin": []string{"https://hub.example"},
	}
	browser, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(proxy.URL, "http"), &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		t.Fatal("trusted Serve rewrite was rejected during WebSocket origin verification")
	}
	defer browser.CloseNow()
	if _, _, err := browser.Read(ctx); err != nil {
		t.Fatal("trusted socket did not receive its initial mode")
	}
	browser.CloseNow()
	streamWait(t, proxyDone)
	streamWait(t, workerDone)
}
