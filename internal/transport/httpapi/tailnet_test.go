package httpapi

import (
	"net/http"
	"testing"
)

func TestValidateTransportConfigTailnetMode(t *testing.T) {
	cases := []struct {
		name    string
		trust   bool
		cert    string
		key     string
		origins []string
		valid   bool
	}{
		{name: "tailnet alone", valid: true},
		{name: "tailnet with public origin", origins: []string{"https://hub.example.ts.net"}, valid: true},
		{name: "tailnet with file certificates", cert: "/tmp/cert.pem", key: "/tmp/key.pem"},
		{name: "tailnet with proxy trust", trust: true},
		{name: "tailnet with http origin", origins: []string{"http://hub.example.ts.net"}},
		{name: "tailnet with loopback origin", origins: []string{"https://127.0.0.1:7434"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateTransportConfig("127.0.0.1", test.cert, test.key, test.trust, test.origins, TailnetTransport{Enabled: true})
			if valid := err == nil; valid != test.valid {
				t.Fatalf("valid = %v (%v), want %v", valid, err, test.valid)
			}
		})
	}
}

func TestValidateTransportConfigTailnetRequiresLoopbackHost(t *testing.T) {
	if err := ValidateTransportConfig("0.0.0.0", "", "", false, nil, TailnetTransport{Enabled: true}); err == nil {
		t.Fatal("tailnet mode must keep the Hub listener on loopback")
	}
}

func TestTailnetOriginOnlyAcceptsTheCertificateDomain(t *testing.T) {
	s := &Server{TailnetDomains: map[string]bool{"mibook-embed.tail8a7068.ts.net": true}}
	cases := []struct {
		origin string
		host   string
		valid  bool
	}{
		{"https://mibook-embed.tail8a7068.ts.net", "mibook-embed.tail8a7068.ts.net", true},
		{"https://mibook-embed.tail8a7068.ts.net:443", "mibook-embed.tail8a7068.ts.net", true},
		{"https://mibook-embed.tail8a7068.ts.net:8443", "mibook-embed.tail8a7068.ts.net", false},
		{"http://mibook-embed.tail8a7068.ts.net", "mibook-embed.tail8a7068.ts.net", false},
		{"https://mibook.tail8a7068.ts.net", "mibook.tail8a7068.ts.net", false},
		{"https://100.101.102.103", "100.101.102.103", false},
	}
	for _, test := range cases {
		request, err := http.NewRequest(http.MethodGet, "http://"+test.host+"/api/auth/status", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = test.host
		if valid := s.originAllowed(request.Host, test.origin); valid != test.valid {
			t.Fatalf("origin %q valid = %v, want %v", test.origin, valid, test.valid)
		}
	}
}

func TestTailnetOriginIgnoresServersWithoutAnEmbeddedNode(t *testing.T) {
	s := &Server{PublicOrigins: map[string]bool{"https://hub.example.com:443": true}}
	if s.originAllowed("127.0.0.1:7434", "https://hub.example.ts.net") {
		t.Fatal("a Hub without an embedded node must not accept unlisted tailnet origins")
	}
	if !s.originAllowed("127.0.0.1:7434", "https://hub.example.com") {
		t.Fatal("an explicit public origin must still be accepted")
	}
}
