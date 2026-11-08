package httpapi

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"agentrepo/internal/sessions"
	terminal "agentrepo/internal/terminal"
	"agentrepo/internal/testsupport"
)

const (
	authIDA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	authIDB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

func TestHubRejectsUnauthenticatedAPIEventsAndTerminal(t *testing.T) {
	srv, projectA, _, keyA, _ := newHubServer(t)
	first := hubCall(t, srv, http.MethodGet, "/api/sessions", "", "", "", nil)
	if first.Code != http.StatusUnauthorized {
		t.Fatalf("sessions = %d %s", first.Code, first.Body.String())
	}
	requests := []struct{ method, path, accept string }{
		{http.MethodGet, "/api/events", "text/event-stream"},
		{http.MethodGet, "/api/launches/any/terminal", ""},
		{http.MethodGet, "/api/sessions/" + keyA + "/history", ""},
	}
	for _, req := range requests {
		header := http.Header{}
		if req.accept != "" {
			header.Set("Accept", req.accept)
		}
		got := hubCall(t, srv, req.method, req.path, "", "", "", header)
		if got.Code != http.StatusUnauthorized || !bytes.Equal(got.Body.Bytes(), first.Body.Bytes()) {
			t.Fatalf("%s %s = %d %q, want the same 401 as %q", req.method, req.path, got.Code, got.Body.String(), first.Body.String())
		}
	}

	page := hubCall(t, srv, http.MethodGet, "/", "", "", "", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("login page = %d", page.Code)
	}
	status := hubCall(t, srv, http.MethodGet, "/api/auth/status", "", "", "", nil)
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"authenticated":false`) {
		t.Fatalf("status = %d %s", status.Code, status.Body.String())
	}

	logged := hubCall(t, srv, http.MethodPost, "/api/auth/login", "", `{"password":"wrong"}`, "", nil)
	if logged.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d %s", logged.Code, logged.Body.String())
	}
	logged = hubCall(t, srv, http.MethodPost, "/api/auth/login", "", `{"password":"admin-pass"}`, "", nil)
	if logged.Code != http.StatusOK {
		t.Fatalf("login = %d %s", logged.Code, logged.Body.String())
	}
	cookie := cookieFrom(t, logged)
	if !strings.Contains(logged.Header().Get("Set-Cookie"), "HttpOnly") || !strings.Contains(logged.Header().Get("Set-Cookie"), "SameSite=Lax") {
		t.Fatalf("cookie = %s", logged.Header().Get("Set-Cookie"))
	}

	listed := hubCall(t, srv, http.MethodGet, "/api/sessions", "", "", "", headerCookie(cookie))
	if listed.Code != http.StatusOK || !jsonContains(listed.Body.String(), projectA) || !jsonContains(listed.Body.String(), authIDB) {
		t.Fatalf("admin list = %d %s", listed.Code, listed.Body.String())
	}
	eventsHeader := headerCookie(cookie)
	eventsHeader.Set("Accept", "text/event-stream")
	events := hubCall(t, srv, http.MethodGet, "/api/events?once=1", "", "", "", eventsHeader)
	if events.Code != http.StatusOK {
		t.Fatalf("authenticated SSE = %d %s", events.Code, events.Body.String())
	}
	terminal := hubCall(t, srv, http.MethodGet, "/api/launches/any/terminal", "", "", "", headerCookie(cookie))
	if terminal.Code == http.StatusUnauthorized {
		t.Fatalf("authenticated terminal still 401: %s", terminal.Body.String())
	}
	history := hubCall(t, srv, http.MethodGet, "/api/sessions/"+keyA+"/history", "", "", "", headerCookie(cookie))
	if history.Code != http.StatusOK {
		t.Fatalf("history = %d %s", history.Code, history.Body.String())
	}
	missing := hubCall(t, srv, http.MethodGet, "/api/sessions/missing-session/history", "", "", "", headerCookie(cookie))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("admin missing session = %d %s", missing.Code, missing.Body.String())
	}

	out := hubCall(t, srv, http.MethodPost, "/api/auth/logout", "", "{}", "http://127.0.0.1:7433", headerCookie(cookie))
	if out.Code != http.StatusOK {
		t.Fatalf("logout = %d %s", out.Code, out.Body.String())
	}
	again := hubCall(t, srv, http.MethodGet, "/api/sessions", "", "", "", headerCookie(cookie))
	if again.Code != http.StatusUnauthorized {
		t.Fatalf("after logout = %d %s", again.Code, again.Body.String())
	}
}

func TestScopedTokenHidesUnauthorizedAndMissingRepos(t *testing.T) {
	srv, projectA, projectB, keyA, keyB := newHubServer(t)
	admin := loginAdmin(t, srv)
	issued := hubCall(t, srv, http.MethodPost, "/api/auth/tokens", "", mustJSON(t, map[string]any{
		"label": "受限", "allowedRepos": []string{authFixtureRepoKey(t, srv, keyA)},
	}), "http://127.0.0.1:7433", headerCookie(admin))
	if issued.Code != http.StatusOK {
		t.Fatalf("issue = %d %s", issued.Code, issued.Body.String())
	}
	var tokenBody struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &tokenBody); err != nil || !strings.HasPrefix(tokenBody.Token, "art_") {
		t.Fatalf("token body = %s %v", issued.Body.String(), err)
	}

	denied := []struct{ method, path, body string }{
		{http.MethodGet, "/api/sessions?repo=" + url.QueryEscape(projectB), ""},
		{http.MethodGet, "/api/sessions?repo=" + url.QueryEscape("does-not-exist"), ""},
		{http.MethodGet, "/api/sessions/" + keyB + "/history", ""},
		{http.MethodGet, "/api/sessions/missing-session/history", ""},
		{http.MethodPatch, "/api/sessions/" + keyB, `{"title":"越权"}`},
		{http.MethodPatch, "/api/sessions/missing-session", `{"title":"越权"}`},
		{http.MethodPost, "/api/sessions/" + keyB + "/open", `{}`},
		{http.MethodPost, "/api/sessions/missing-session/open", `{}`},
		{http.MethodGet, "/api/launches/missing-launch/terminal", ""},
	}
	var want []byte
	for i, req := range denied {
		got := hubCall(t, srv, req.method, req.path, tokenBody.Token, req.body, "", nil)
		if got.Code != http.StatusForbidden {
			t.Fatalf("%s %s = %d %s", req.method, req.path, got.Code, got.Body.String())
		}
		if jsonContains(got.Body.String(), projectB) || jsonContains(got.Body.String(), keyB) ||
			jsonContains(got.Body.String(), authIDB) || jsonContains(got.Body.String(), "does-not-exist") {
			t.Fatalf("403 leaked the target: %s", got.Body.String())
		}
		if i == 0 {
			want = append([]byte(nil), got.Body.Bytes()...)
			continue
		}
		if !bytes.Equal(got.Body.Bytes(), want) {
			t.Fatalf("%s %s body = %q, want %q", req.method, req.path, got.Body.String(), want)
		}
	}

	allowed := hubCall(t, srv, http.MethodGet, "/api/sessions?repo="+url.QueryEscape(projectA), tokenBody.Token, "", "", nil)
	if allowed.Code != http.StatusOK || !jsonContains(allowed.Body.String(), authIDA) || jsonContains(allowed.Body.String(), authIDB) {
		t.Fatalf("allowed repo = %d %s", allowed.Code, allowed.Body.String())
	}
	list := hubCall(t, srv, http.MethodGet, "/api/sessions", tokenBody.Token, "", "", nil)
	if list.Code != http.StatusOK || jsonContains(list.Body.String(), projectB) || jsonContains(list.Body.String(), authIDB) {
		t.Fatalf("scoped list leaked beta: %s", list.Body.String())
	}
	opened := hubCall(t, srv, http.MethodPost, "/api/sessions/"+keyA+"/open", tokenBody.Token, `{}`, "", nil)
	if opened.Code == http.StatusForbidden {
		t.Fatalf("allowed session was forbidden: %s", opened.Body.String())
	}
	devices := hubCall(t, srv, http.MethodGet, "/api/hub/devices", tokenBody.Token, "", "", nil)
	if devices.Code != http.StatusForbidden || bytes.Equal(devices.Body.Bytes(), want) {
		t.Fatalf("device denial must differ from a repository denial: %d %s", devices.Code, devices.Body.String())
	}

	asCookie := hubCall(t, srv, http.MethodPost, "/api/auth/login", "", mustJSON(t, map[string]string{"token": tokenBody.Token}), "", nil)
	if asCookie.Code != http.StatusOK {
		t.Fatalf("token login = %d %s", asCookie.Code, asCookie.Body.String())
	}
	scopedCookie := cookieFrom(t, asCookie)
	viaCookie := hubCall(t, srv, http.MethodGet, "/api/sessions", "", "", "", headerCookie(scopedCookie))
	if viaCookie.Code != http.StatusOK || jsonContains(viaCookie.Body.String(), projectB) {
		t.Fatalf("cookie scope = %d %s", viaCookie.Code, viaCookie.Body.String())
	}
	noOrigin := hubCall(t, srv, http.MethodPost, "/api/refresh", "", "{}", "", headerCookie(scopedCookie))
	if noOrigin.Code != http.StatusForbidden {
		t.Fatalf("cookie write without origin = %d %s", noOrigin.Code, noOrigin.Body.String())
	}
	withBearer := hubCall(t, srv, http.MethodPost, "/api/refresh", tokenBody.Token, "{}", "", nil)
	if withBearer.Code != http.StatusOK {
		t.Fatalf("bearer refresh = %d %s", withBearer.Code, withBearer.Body.String())
	}

	adminMissing := hubCall(t, srv, http.MethodGet, "/api/sessions?repo="+url.QueryEscape("does-not-exist"), "", "", "", headerCookie(admin))
	if adminMissing.Code != http.StatusOK {
		t.Fatalf("admin probe = %d %s", adminMissing.Code, adminMissing.Body.String())
	}
}

func TestScopedStatusHidesRootsAndForeignLaunches(t *testing.T) {
	srv, projectA, projectB, keyA, keyB := newHubServer(t)
	manager, err := testsupport.NewTerminal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv.Terminal = manager
	orphanCWD := filepath.Join(t.TempDir(), "orphan-secret-cwd")
	emptyKeyCWD := filepath.Join(t.TempDir(), "empty-key-secret-cwd")
	const (
		allowedID   = "launch-allowed-0000000000000001"
		forbiddenID = "launch-forbidden-00000000000001"
		orphanID    = "launch-orphan-000000000000000001"
		emptyKeyID  = "launch-empty-key-00000000000001"
		orphanKey   = "new-codex-0011223344556677"
	)
	now := time.Now().UTC()
	writeLaunchSpec(t, manager.Dir, terminal.Spec{ID: allowedID, Key: keyA, Agent: "codex", CWD: projectA, Created: now})
	writeLaunchSpec(t, manager.Dir, terminal.Spec{ID: forbiddenID, Key: keyB, Agent: "codex", CWD: projectB, Created: now})
	writeLaunchSpec(t, manager.Dir, terminal.Spec{ID: orphanID, Key: orphanKey, Agent: "codex", CWD: orphanCWD, Created: now})
	writeLaunchSpec(t, manager.Dir, terminal.Spec{ID: emptyKeyID, Agent: "codex", CWD: emptyKeyCWD, Created: now})

	admin := loginAdmin(t, srv)
	adminRes := hubCall(t, srv, http.MethodGet, "/api/status", "", "", "", headerCookie(admin))
	if adminRes.Code != http.StatusOK {
		t.Fatalf("admin status = %d %s", adminRes.Code, adminRes.Body.String())
	}
	var full statusBody
	if err := json.Unmarshal(adminRes.Body.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	if len(full.Roots) != 1 || full.Roots[0].Agent != "codex" || full.Roots[0].Home == "" {
		t.Fatalf("admin roots = %+v", full.Roots)
	}
	if !statusHasLaunch(full.Launches, allowedID, keyA, projectA) ||
		!statusHasLaunch(full.Launches, forbiddenID, keyB, projectB) ||
		!statusHasLaunch(full.Launches, orphanID, orphanKey, orphanCWD) ||
		!statusHasLaunch(full.Launches, emptyKeyID, "", emptyKeyCWD) {
		t.Fatalf("admin launches = %+v", full.Launches)
	}

	issued := hubCall(t, srv, http.MethodPost, "/api/auth/tokens", "", mustJSON(t, map[string]any{
		"label": "受限", "allowedRepos": []string{authFixtureRepoKey(t, srv, keyA)},
	}), "http://127.0.0.1:7433", headerCookie(admin))
	if issued.Code != http.StatusOK {
		t.Fatalf("issue = %d %s", issued.Code, issued.Body.String())
	}
	var tokenBody struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &tokenBody); err != nil || tokenBody.Token == "" {
		t.Fatalf("token body = %s %v", issued.Body.String(), err)
	}
	scoped := hubCall(t, srv, http.MethodGet, "/api/status", tokenBody.Token, "", "", nil)
	if scoped.Code != http.StatusOK {
		t.Fatalf("scoped status = %d %s", scoped.Code, scoped.Body.String())
	}
	var limited statusBody
	if err := json.Unmarshal(scoped.Body.Bytes(), &limited); err != nil {
		t.Fatal(err)
	}
	if len(limited.Roots) != 1 || limited.Roots[0].Agent != "codex" || limited.Roots[0].Home != "" {
		t.Fatalf("scoped roots = %+v", limited.Roots)
	}
	if len(limited.Launches) != 1 || !statusHasLaunch(limited.Launches, allowedID, keyA, projectA) {
		t.Fatalf("scoped launches = %+v", limited.Launches)
	}
	raw := scoped.Body.String()
	for _, secret := range []string{full.Roots[0].Home, projectB, keyB, forbiddenID, orphanCWD, orphanID, orphanKey, emptyKeyCWD, emptyKeyID} {
		if jsonContains(raw, secret) {
			t.Fatalf("scoped status leaked %q in %s", secret, raw)
		}
	}
}

func TestLocalModeReportsNoLogin(t *testing.T) {
	srv := testServer(t, t.TempDir())
	status := hubCall(t, srv, http.MethodGet, "/api/auth/status", "", "", "", nil)
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"mode":"local"`) || !strings.Contains(status.Body.String(), `"authenticated":true`) {
		t.Fatalf("local status = %d %s", status.Code, status.Body.String())
	}
	sessions := hubCall(t, srv, http.MethodGet, "/api/sessions", "", "", "", nil)
	if sessions.Code != http.StatusOK {
		t.Fatalf("local sessions = %d %s", sessions.Code, sessions.Body.String())
	}
}

// authFixtureRepoKey obtains the stable identity already in this fixture's
// directory. HTTP token issuance deliberately does not accept a project-path alias.
func authFixtureRepoKey(t *testing.T, srv *Server, key string) string {
	t.Helper()
	item, ok, err := srv.Sessions.Get(key)
	if err != nil || !ok || item.RepoKey == "" {
		t.Fatalf("fixture session has no stable repository identity: found=%v err=%v", ok, err)
	}
	return item.RepoKey
}

func newHubServer(t *testing.T) (*Server, string, string, string, string) {
	t.Helper()
	data := t.TempDir()
	home := t.TempDir()
	projectA := filepath.Join(t.TempDir(), "alpha-repo")
	projectB := filepath.Join(t.TempDir(), "beta-repo")
	if err := os.MkdirAll(projectA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projectB, 0o700); err != nil {
		t.Fatal(err)
	}
	writeAuthSession(t, home, projectA, authIDA, "a.jsonl")
	writeAuthSession(t, home, projectB, authIDB, "b.jsonl")
	svc, err := testsupport.OpenLocal(data, []sessions.Root{{Agent: "codex", Home: home}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if _, _, err := svc.Refresh(); err != nil {
		t.Fatal(err)
	}
	svc.EnableAuth("admin-pass")
	var assets fs.FS = fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>AgentRepo</title>")}}
	return &Server{
		Sessions: svc, Blobs: svc.Blobs(),
		Auth:         svc.Authenticator(),
		Devices:      svc.DeviceHub(),
		Assets:       assets,
		AllowedHosts: Hosts("7433"),
	}, projectA, projectB, sessions.Key("codex", authIDA), sessions.Key("codex", authIDB)
}

type statusBody struct {
	Roots []struct {
		Agent string `json:"agent"`
		Home  string `json:"home"`
	} `json:"roots"`
	Launches []terminal.Launch `json:"launches"`
}

func statusHasLaunch(launches []terminal.Launch, id, key, cwd string) bool {
	for _, launch := range launches {
		if launch.ID == id && launch.Key == key && launch.CWD == cwd {
			return true
		}
	}
	return false
}

func writeLaunchSpec(t *testing.T, dir string, spec terminal.Spec) {
	t.Helper()
	path := filepath.Join(dir, "launches", spec.ID+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeAuthSession(t *testing.T, home, cwd, id, name string) {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "10", "28", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	cwdJSON, err := json.Marshal(cwd)
	if err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	body.WriteString(`{"timestamp":"2026-10-28T09:00:00Z","type":"session_meta","payload":{"id":"`)
	body.WriteString(id)
	body.WriteString(`","cwd":`)
	body.Write(cwdJSON)
	body.WriteString("}}\n")
	body.WriteString(`{"timestamp":"2026-10-28T09:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"你好"}]}}` + "\n")
	if err := os.WriteFile(path, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func loginAdmin(t *testing.T, srv *Server) string {
	t.Helper()
	logged := hubCall(t, srv, http.MethodPost, "/api/auth/login", "", `{"password":"admin-pass"}`, "", nil)
	if logged.Code != http.StatusOK {
		t.Fatalf("login = %d %s", logged.Code, logged.Body.String())
	}
	return cookieFrom(t, logged)
}

func cookieFrom(t *testing.T, res *httptest.ResponseRecorder) string {
	t.Helper()
	for _, cookie := range res.Result().Cookies() {
		if cookie.Name == sessionCookie && cookie.Value != "" {
			return cookie.Value
		}
	}
	t.Fatalf("missing session cookie: %s", res.Header().Get("Set-Cookie"))
	return ""
}

func headerCookie(value string) http.Header {
	return http.Header{"Cookie": []string{sessionCookie + "=" + value}}
}

func jsonContains(body, value string) bool {
	encoded, err := json.Marshal(value)
	if err != nil {
		return false
	}
	return strings.Contains(body, string(encoded))
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func hubCall(t *testing.T, srv *Server, method, path, bearer, body, origin string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "127.0.0.1:7433"
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for key, values := range header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}
