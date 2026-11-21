package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// /api/hub/devices/pair is public: anyone who can reach the Hub may submit
// one-time codes. It must share the login IP limiter, or an unauthenticated
// flood reaches SQLite (and the device registry) at full rate. Pairing failures
// use a bucket distinct from login's so pairing misses cannot lock an
// administrator out of the password form.
func TestPairEndpointUsesIPRateLimit(t *testing.T) {
	s, _, _, _, _ := newHubServer(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	limiter, err := newLoginLimiter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	s.loginLimits = limiter

	const peer = "198.51.100.7:4000"
	pair := func(peer, body string) *httptest.ResponseRecorder {
		return securityRequest(s, http.MethodPost, "/api/hub/devices/pair", body,
			"127.0.0.1:7433", "http://127.0.0.1:7433", peer, nil)
	}
	badCode := `{"token":"arp_wrong","deviceId":"dev-badpair01","runtimeId":"rt-badpair01"}`
	for i := 0; i < loginFailures; i++ {
		if got := pair(peer, badCode); got.Code != http.StatusUnauthorized {
			t.Fatalf("pair attempt %d = %d %s", i, got.Code, got.Body.String())
		}
	}
	blocked := pair(peer, badCode)
	if blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("blocked pair = %d %s", blocked.Code, blocked.Body.String())
	}
	if blocked.Header().Get("Retry-After") == "" {
		t.Fatal("rate-limited pairing response carried no Retry-After")
	}
	// A different peer keeps its own budget.
	if other := pair("203.0.113.9:3000", badCode); other.Code != http.StatusUnauthorized {
		t.Fatalf("other peer = %d %s", other.Code, other.Body.String())
	}
	// Login from the blocked peer is unaffected: pairing has its own bucket.
	if login := securityRequest(s, http.MethodPost, "/api/auth/login", `{"password":"admin-pass"}`,
		"127.0.0.1:7433", "http://127.0.0.1:7433", peer, nil); login.Code == http.StatusTooManyRequests {
		t.Fatal("pairing failures locked the login form")
	}
	// After the cooldown the same peer may pair again; a valid code succeeds and
	// does not extend the earlier failure window.
	now = now.Add(loginCooldown)
	pairing, err := s.Devices.CreatePairing(context.Background(), "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	body := mustJSON(t, map[string]string{
		"token": pairing.Token, "deviceId": "dev-goodpair01", "runtimeId": "rt-goodpair01", "name": "desk",
	})
	if got := pair(peer, body); got.Code != http.StatusOK {
		t.Fatalf("pair after cooldown = %d %s", got.Code, got.Body.String())
	}
}
