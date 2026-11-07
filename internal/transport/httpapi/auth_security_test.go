package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/auth"
)

// These regression sources have not been executed for this change.
func securityRequest(s *Server, method, path, body, host, origin, peer string, headers http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host, r.RemoteAddr = host, peer
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if method != http.MethodGet && method != http.MethodHead {
		r.Header.Set("Content-Type", "application/json")
	}
	for name, values := range headers {
		for _, value := range values {
			r.Header.Add(name, value)
		}
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func securityHub(t *testing.T) *Server {
	t.Helper()
	s, _, _, _, _ := newHubServer(t)
	origins, hosts, err := ParsePublicOrigins([]string{"https://hub.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	s.PublicOrigins, s.TrustTailscaleServe = origins, true
	for host := range hosts {
		s.AllowedHosts[host] = true
	}
	return s
}

func TestServeTrustMustBeExplicitAndRestricted(t *testing.T) {
	for _, test := range []struct {
		origins []string
		trust   bool
		valid   bool
	}{
		{nil, false, true},
		{[]string{"https://hub.example.test"}, false, false},
		{[]string{"https://hub.example.test"}, true, true},
		{nil, true, false},
		{[]string{"http://hub.example.test"}, true, false},
		{[]string{"https://localhost:7433"}, true, false},
		{[]string{"https://hub.example.test/path"}, true, false},
	} {
		if valid := ValidateServeTrust(test.origins, test.trust) == nil; valid != test.valid {
			t.Fatal("Serve trust validation did not enforce the configured boundary")
		}
	}
}

func TestSecureCookieProxyAndLoopbackLogoutAttributes(t *testing.T) {
	s := securityHub(t)
	proxy := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`,
		"127.0.0.1:7433", "https://hub.example.test", "127.0.0.1:2000", nil)
	if proxy.Code != http.StatusOK {
		t.Fatal("trusted proxy login failed")
	}
	cookies := proxy.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].Path != "/" || cookies[0].Domain != "" {
		t.Fatal("proxy cookie properties are unsafe")
	}
	logout := securityRequest(s, "POST", "/api/auth/logout", `{}`, "127.0.0.1:7433", "https://hub.example.test", "127.0.0.1:2000", headerCookie(cookies[0].Value))
	cleared := logout.Result().Cookies()
	if logout.Code != http.StatusOK || len(cleared) != 1 || !cleared[0].Secure || !cleared[0].HttpOnly || cleared[0].MaxAge >= 0 || cleared[0].SameSite != http.SameSiteLaxMode || cleared[0].Path != "/" {
		t.Fatal("logout did not clear the same secure cookie scope")
	}
	local := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`, "127.0.0.1:7433", "http://127.0.0.1:7433", "127.0.0.1:2001", nil)
	if local.Code != http.StatusOK || len(local.Result().Cookies()) != 1 || local.Result().Cookies()[0].Secure {
		t.Fatal("explicit local HTTP management was broken")
	}
}

func TestForgedForwardingHeadersDoNotGrantProxyTrustOrIdentity(t *testing.T) {
	s := securityHub(t)
	r := httptest.NewRequest("POST", "/api/auth/login", nil)
	r.Host, r.RemoteAddr = "127.0.0.1:7433", "192.0.2.1:3000"
	r.Header.Set("Origin", "https://hub.example.test")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("Forwarded", "for=100.64.0.1;proto=https")
	r.Header.Set("Tailscale-User-Login", "forged@example.test")
	if s.trustedServeRequest(r) || s.secureSessionCookie(r) || strings.Contains(s.loginIdentity(r), "forged") {
		t.Fatal("untrusted forwarding headers influenced the security boundary")
	}
	denied := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`, r.Host, r.Header.Get("Origin"), r.RemoteAddr, http.Header{"X-Forwarded-Proto": {"https"}, "Tailscale-User-Login": {"forged@example.test"}})
	if denied.Code != http.StatusForbidden {
		t.Fatal("untrusted external HTTPS request was admitted")
	}
	r.RemoteAddr = "127.0.0.1:3000"
	if !s.trustedServeRequest(r) || !strings.HasPrefix(s.loginIdentity(r), "serve-user:") {
		t.Fatal("explicit same-host Serve trust was not applied")
	}
	s.TrustTailscaleServe = false
	if s.trustedServeRequest(r) || strings.Contains(s.loginIdentity(r), "forged") {
		t.Fatal("proxy flag was not required")
	}
	r.TLS = &tls.ConnectionState{}
	if !s.secureSessionCookie(r) {
		t.Fatal("direct TLS was not recognized")
	}
}

func TestOriginAndCredentialJSONErrorsStayStrictAndSanitized(t *testing.T) {
	s := securityHub(t)
	for _, origin := range []string{"https://user@hub.example.test", "https://hub.example.test/path", "https://hub.example.test?private=value", "https://hub.example.test#fragment"} {
		got := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`, "127.0.0.1:7433", origin, "127.0.0.1:1234", nil)
		if got.Code != http.StatusForbidden {
			t.Fatal("malformed Origin bypassed the guard")
		}
	}
	duplicate := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`, "127.0.0.1:7433", "https://hub.example.test", "127.0.0.1:1234", http.Header{"Origin": {"https://hub.example.test"}})
	if duplicate.Code != http.StatusForbidden {
		t.Fatal("duplicate Origin was accepted")
	}
	invalid := securityRequest(s, "POST", "/api/auth/login", `{"password":"wrong","art_private-fixture-key":1}`, "127.0.0.1:7433", "http://127.0.0.1:7433", "127.0.0.1:1234", nil)
	if invalid.Code != http.StatusBadRequest || strings.Contains(invalid.Body.String(), "art_private-fixture-key") {
		t.Fatal("credential JSON error reflected supplied input")
	}
	if err := ValidateServeTrust([]string{"https://secret-fixture@hub.example.test"}, true); err == nil || strings.Contains(err.Error(), "secret-fixture") {
		t.Fatal("proxy configuration error reflected URL credentials")
	}
	admin := loginAdmin(t, s)
	missingOrigin := hubCall(t, s, "POST", "/api/auth/tokens", "", `{"allowedRepos":["*"],"confirmAllRepos":true}`, "", headerCookie(admin))
	if missingOrigin.Code != http.StatusForbidden {
		t.Fatal("Cookie CSRF Origin requirement was relaxed")
	}
}

func TestTokenAdministrationRevokesRootAndBrowserWithoutLeakingSecrets(t *testing.T) {
	s, _, _, _, _ := newHubServer(t)
	admin := loginAdmin(t, s)
	origin := "http://127.0.0.1:7433"
	issued := hubCall(t, s, "POST", "/api/auth/tokens", "", `{"label":"member","allowedRepos":["git:github.com/team/a"]}`, origin, headerCookie(admin))
	if issued.Code != http.StatusOK {
		t.Fatal("canonical bootstrap grant was rejected")
	}
	var value struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &value); err != nil || value.ID == "" || !strings.HasPrefix(value.Token, "art_") {
		t.Fatal("issuance metadata missing")
	}
	member := hubCall(t, s, "POST", "/api/auth/login", "", mustJSON(t, map[string]string{"token": value.Token}), origin, nil)
	if member.Code != http.StatusOK {
		t.Fatal("access-token login failed")
	}
	browser := cookieFrom(t, member)
	listed := hubCall(t, s, "GET", "/api/auth/tokens?limit=1", "", "", "", headerCookie(admin))
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), value.ID) || strings.Contains(listed.Body.String(), value.Token) || strings.Contains(listed.Body.String(), "token_hash") || strings.Contains(listed.Body.String(), `"token":`) {
		t.Fatal("metadata list omitted root or exposed a credential")
	}
	for _, path := range []string{"/api/auth/tokens", "/api/hub/devices"} {
		denied := hubCall(t, s, "GET", path, value.Token, "", "", nil)
		if denied.Code != http.StatusForbidden {
			t.Fatal("member accessed administrator route")
		}
	}
	if denied := hubCall(t, s, "POST", "/api/auth/tokens/"+value.ID+"/revoke", value.Token, `{}`, "", nil); denied.Code != http.StatusForbidden {
		t.Fatal("member revoked a root")
	}
	for i := 0; i < 2; i++ {
		revoked := hubCall(t, s, "POST", "/api/auth/tokens/"+value.ID+"/revoke", "", `{}`, origin, headerCookie(admin))
		if revoked.Code != http.StatusOK {
			t.Fatal("root revocation was not idempotent")
		}
	}
	if got := hubCall(t, s, "GET", "/api/sessions", value.Token, "", "", nil); got.Code != http.StatusUnauthorized {
		t.Fatal("revoked root still authenticates")
	}
	if got := hubCall(t, s, "GET", "/api/sessions", "", "", "", headerCookie(browser)); got.Code != http.StatusUnauthorized {
		t.Fatal("revoked parent's browser still authenticates")
	}
	if got := hubCall(t, s, "GET", "/api/auth/tokens?limit=101", "", "", "", headerCookie(admin)); got.Code != http.StatusBadRequest {
		t.Fatal("token pagination was not bounded")
	}
}

func TestHTTPLoginRetryAfterIgnoresForgedIdentityAndRecovers(t *testing.T) {
	s, _, _, _, _ := newHubServer(t)
	now := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	limiter, err := newLoginLimiter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	s.loginLimits = limiter
	for i := 0; i < loginFailures; i++ {
		headers := http.Header{"Tailscale-User-Login": {"different-" + string(rune('a'+i)) + "@example.test"}, "X-Forwarded-For": {"100.64.0.1"}}
		got := securityRequest(s, "POST", "/api/auth/login", `{"password":"wrong"}`, "127.0.0.1:7433", "http://127.0.0.1:7433", "127.0.0.1:1234", headers)
		if got.Code != http.StatusUnauthorized {
			t.Fatal("failed login response changed before threshold")
		}
	}
	blocked := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`, "127.0.0.1:7433", "http://127.0.0.1:7433", "127.0.0.1:1234", nil)
	if blocked.Code != http.StatusTooManyRequests || blocked.Header().Get("Retry-After") != "300" {
		t.Fatal("missing bounded Retry-After response")
	}
	now = now.Add(loginCooldown)
	good := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`, "127.0.0.1:7433", "http://127.0.0.1:7433", "127.0.0.1:1234", nil)
	if good.Code != http.StatusOK {
		t.Fatal("HTTP login did not recover after cooldown")
	}
}

func TestKnownMemberTokenCannotResetAdministratorPasswordFailures(t *testing.T) {
	s, _, _, _, _ := newHubServer(t)
	issued, err := s.Auth.IssueAccessToken(context.Background(), "member fixture", []string{"git:github.com/team/a"})
	if err != nil {
		t.Fatal("fixture access token issuance failed")
	}
	request := func(body string) *httptest.ResponseRecorder {
		return securityRequest(s, "POST", "/api/auth/login", body, "127.0.0.1:7433", "http://127.0.0.1:7433", "192.0.2.1:1234", nil)
	}
	validTokenBody := mustJSON(t, map[string]string{"token": issued.Token})
	for i := 0; i < loginFailures-1; i++ {
		if got := request(`{"password":"wrong"}`); got.Code != http.StatusUnauthorized {
			t.Fatal("unexpected password failure status")
		}
		if got := request(validTokenBody); got.Code != http.StatusOK {
			t.Fatal("valid member token fixture did not authenticate")
		}
	}
	if got := request(`{"password":"wrong"}`); got.Code != http.StatusUnauthorized {
		t.Fatal("fifth wrong password was not evaluated")
	}
	if got := request(validTokenBody); got.Code != http.StatusTooManyRequests {
		t.Fatal("known member token cleared administrator guessing quota")
	}
}

type unavailableLoginAuth struct{ AuthService }

func (a unavailableLoginAuth) LoginPassword(context.Context, string) (string, auth.AuthPrincipal, error) {
	return "", auth.AuthPrincipal{}, errors.New("private-storage-diagnostic")
}

func TestHTTPStorageFailuresDoNotConsumeCredentialFailureQuota(t *testing.T) {
	s, _, _, _, _ := newHubServer(t)
	original := s.Auth
	s.Auth = unavailableLoginAuth{original}
	for i := 0; i < loginFailures; i++ {
		got := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`, "127.0.0.1:7433", "http://127.0.0.1:7433", "127.0.0.1:1234", nil)
		if got.Code != http.StatusInternalServerError || strings.Contains(got.Body.String(), "private-storage-diagnostic") {
			t.Fatal("storage error was penalized or exposed")
		}
	}
	s.Auth = original
	got := securityRequest(s, "POST", "/api/auth/login", `{"password":"admin-pass"}`, "127.0.0.1:7433", "http://127.0.0.1:7433", "127.0.0.1:1234", nil)
	if got.Code != http.StatusOK {
		t.Fatal("server failures blocked valid credentials")
	}
}

func TestStreamGuardRetainsPrincipalWhileBridgingOriginalCancellation(t *testing.T) {
	s, _, _, _, _ := newHubServer(t)
	raw, principal, err := s.Auth.LoginPassword(context.Background(), "admin-pass")
	if err != nil {
		t.Fatal("fixture login failed")
	}
	original, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracked := context.WithoutCancel(withStreamRequestContext(original))
	r := httptest.NewRequest("GET", "/api/events", nil)
	r = r.WithContext(auth.WithPrincipal(tracked, principal))
	r.Header.Set("Authorization", "Bearer "+raw)
	guard, err := s.newStreamAuthorization(r, nil, time.Hour)
	if err != nil {
		t.Fatal("stream initial authorization failed")
	}
	defer guard.Stop()
	if current, ok := auth.PrincipalFrom(guard.Context()); !ok || current.ID != principal.ID {
		t.Fatal("guard discarded authenticated context values")
	}
	cancel()
	select {
	case <-guard.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("original request cancellation was lost")
	}
}

func TestCanonicalBootstrapKeepsExplicitSourceIndependentPorts(t *testing.T) {
	for _, key := range []string{"git:github.com/team/a", "git:github.com:443/team/a", "git:host:22/team/a", "git:[2001:db8::1]:8443/team/a"} {
		if !canonicalBootstrapGrant(key) {
			t.Fatal("valid stable bootstrap key was changed by a guessed source scheme")
		}
	}
	for _, key := range []string{"git:user:password@host/team/a", "git:host/team/a?secret=1", "git:host:0/team/a", "git:host:65536/team/a", "git:host/team/../a", "git:HOST/team/a"} {
		if canonicalBootstrapGrant(key) {
			t.Fatal("noncanonical bootstrap key was accepted")
		}
	}
}

func TestNewGrantsRequireScopeAndExplicitWildcardConfirmation(t *testing.T) {
	s, _, _, _, _ := newHubServer(t)
	admin := loginAdmin(t, s)
	for _, path := range []string{"/api/auth/tokens", "/api/hub/devices/pairing-tokens"} {
		for _, body := range []string{`{}`, `{"allowedRepos":[]}`, `{"allowedRepos":["*"]}`, `{"allowedRepos":["display-name"]}`, `{"allowedRepos":["git:user:pass@host/repo"]}`, `{"allowedRepos":["local:unknown"]}`} {
			got := hubCall(t, s, "POST", path, "", body, "http://127.0.0.1:7433", headerCookie(admin))
			if got.Code != http.StatusBadRequest {
				t.Fatal("ambiguous or unconfirmed grant was accepted")
			}
		}
		got := hubCall(t, s, "POST", path, "", `{"allowedRepos":["*"],"confirmAllRepos":true}`, "http://127.0.0.1:7433", headerCookie(admin))
		if got.Code != http.StatusOK {
			t.Fatal("explicit wildcard grant was rejected")
		}
	}
}
