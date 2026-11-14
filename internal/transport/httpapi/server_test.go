package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"agentrepo/internal/agentcatalog"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/testsupport"
	"agentrepo/internal/testsupport/legacyjson"
)

const testID = "11111111-1111-4111-8111-111111111111"

func writeCodexTranscript(t *testing.T, home, cwd string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "10", "28", "rollout-test.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []any{
		map[string]any{
			"timestamp": "2026-10-28T09:00:00Z",
			"type":      "session_meta",
			"payload":   map[string]any{"id": testID, "cwd": cwd},
		},
		map[string]any{
			"timestamp": "2026-10-28T09:00:01Z",
			"type":      "response_item",
			"payload": map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]string{"type": "input_text", "text": "修复登录按钮"},
				},
			},
		},
	}
	var b strings.Builder
	for _, line := range lines {
		data, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testServer(t *testing.T, codexHome string) *Server {
	t.Helper()
	return testServerWithData(t, codexHome, t.TempDir())
}

// testServerWithData recreates the server exactly as main does: a fresh
// catalog scan plus a metadata store loaded from dataDir. Reusing one dataDir
// models a service restart.
func testServerWithData(t *testing.T, codexHome, dataDir string) *Server {
	t.Helper()
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	metadata, err := legacyjson.OpenMetadata(dataDir)
	if err != nil {
		t.Fatalf("open metadata: %v", err)
	}
	var assets fs.FS = fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>AgentRepo</title>")},
	}
	return &Server{Sessions: legacyjson.Legacy{Adapters: agentcatalog.Default().Transcripts(), Catalog: catalog, Metadata: metadata}, Assets: assets, AllowedHosts: Hosts("7433")}
}

func serve(t *testing.T, s *Server, method, path, host, origin, secFetchSite, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if host != "" {
		r.Host = host
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if secFetchSite != "" {
		r.Header.Set("Sec-Fetch-Site", secFetchSite)
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestListSessionsContract(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	writeCodexTranscript(t, codexHome, cwd)
	s := testServer(t, codexHome)

	w := serve(t, s, "GET", "/api/sessions", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type = %q", ct)
	}
	// Security headers apply to API responses too.
	for header, want := range map[string]string{
		"Cache-Control":          "no-store",
		"X-Frame-Options":        "DENY",
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
	} {
		if got := w.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "script-src 'unsafe-inline'") {
		t.Errorf("unexpected CSP: %q", csp)
	}

	var payload struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Sessions) != 1 {
		t.Fatalf("sessions = %+v", payload.Sessions)
	}
	got := payload.Sessions[0]
	for _, field := range []string{"key", "id", "agent", "title", "cwd", "project", "updated", "size", "favorite", "hidden"} {
		if _, ok := got[field]; !ok {
			t.Errorf("missing field %q in %+v", field, got)
		}
	}
	if got["agent"] != "codex" || got["id"] != testID {
		t.Errorf("unexpected identity: %+v", got)
	}
	if got["title"] != "修复登录按钮" {
		t.Errorf("title = %v", got["title"])
	}
	if got["cwd"] != cwd || got["project"] != cwd {
		t.Errorf("paths must be returned raw: cwd=%v project=%v want %q", got["cwd"], got["project"], cwd)
	}
	if key, _ := got["key"].(string); key != sessions.Key("codex", testID) {
		t.Errorf("key = %q, want stable hash", key)
	}
	updated, _ := got["updated"].(string)
	if _, err := time.Parse(time.RFC3339, updated); err != nil {
		t.Errorf("updated %q is not RFC3339: %v", updated, err)
	}
	if size, _ := got["size"].(float64); size <= 0 {
		t.Errorf("size = %v", got["size"])
	}
	if got["favorite"] != false || got["hidden"] != false {
		t.Errorf("management flags must default to false: %+v", got)
	}
}

const claudeTestID = "33333333-3333-4333-8333-333333333333"

func writeClaudeTranscript(t *testing.T, home, cwd string) string {
	t.Helper()
	return writeClaudeTranscriptTitled(t, home, cwd, "Claude 会话标题")
}

// writeClaudeTranscriptTitled lets a test pin the first user message, which is
// what the adapter uses as the native title heuristic.
func writeClaudeTranscriptTitled(t *testing.T, home, cwd, firstMessage string) string {
	t.Helper()
	path := filepath.Join(home, "projects", "D--work-app", claudeTestID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []any{
		map[string]any{
			"type":        "user",
			"sessionId":   claudeTestID,
			"cwd":         cwd,
			"isSidechain": false,
			"timestamp":   "2026-10-28T09:00:01Z",
			"message": map[string]any{
				"role":    "user",
				"content": []any{map[string]string{"type": "text", "text": firstMessage}},
			},
		},
		map[string]any{
			"type":      "summary",
			"sessionId": claudeTestID,
			"summary":   "旧版本摘要",
		},
	}
	var b strings.Builder
	for _, line := range lines {
		data, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestListSessionsIncludesBothAgents(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	codexCWD := t.TempDir()
	claudeCWD := t.TempDir()
	writeCodexTranscript(t, codexHome, codexCWD)
	writeClaudeTranscript(t, claudeHome, claudeCWD)

	catalog := testsupport.NewCatalog([]sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
	})
	if _, warnings := catalog.Refresh(); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	assets := fs.FS(fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}})
	s := &Server{Sessions: legacyjson.Legacy{Adapters: agentcatalog.Default().Transcripts(), Catalog: catalog}, Assets: assets, AllowedHosts: Hosts("7433")}

	w := serve(t, s, "GET", "/api/sessions", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var payload struct {
		Sessions []sessions.Session `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Sessions) != 2 {
		t.Fatalf("both agents must share one list, got %+v", payload.Sessions)
	}
	byAgent := map[string]sessions.Session{}
	for _, session := range payload.Sessions {
		byAgent[session.Agent] = session
	}
	claude, ok := byAgent["claude"]
	if !ok {
		t.Fatalf("claude session missing from the shared list: %+v", payload.Sessions)
	}
	if claude.ID != claudeTestID || claude.Title != "Claude 会话标题" || claude.CWD != claudeCWD {
		t.Fatalf("unexpected claude session: %+v", claude)
	}
	if claude.Key != sessions.Key("claude", claudeTestID) {
		t.Fatalf("claude key = %q, want stable hash", claude.Key)
	}
	if _, ok := byAgent["codex"]; !ok {
		t.Fatalf("codex session missing from the shared list: %+v", payload.Sessions)
	}
}

// searchServer builds a two-agent catalog whose working directories share the
// basename "app" but differ in their parent, so path search and project
// grouping are exercised against the same fixture.
func searchServer(t *testing.T, dataDir string) *Server {
	t.Helper()
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	root := t.TempDir()
	codexCWD := filepath.Join(root, "alpha", "app")
	claudeCWD := filepath.Join(root, "beta", "app")
	writeCodexTranscript(t, codexHome, codexCWD)
	writeClaudeTranscriptTitled(t, claudeHome, claudeCWD, "Fix Login Button")

	catalog := testsupport.NewCatalog([]sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
	})
	if _, warnings := catalog.Refresh(); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	metadata, err := legacyjson.OpenMetadata(dataDir)
	if err != nil {
		t.Fatalf("open metadata: %v", err)
	}
	assets := fs.FS(fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}})
	return &Server{Sessions: legacyjson.Legacy{Adapters: agentcatalog.Default().Transcripts(), Catalog: catalog, Metadata: metadata}, Assets: assets, AllowedHosts: Hosts("7433")}
}

func searchIDs(t *testing.T, s *Server, query string) []string {
	t.Helper()
	w := serve(t, s, "GET", "/api/sessions?q="+url.QueryEscape(query), "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("q=%q: %d %s", query, w.Code, w.Body.String())
	}
	var payload struct {
		Sessions []sessions.Session `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("q=%q: decode %v (%s)", query, err, w.Body.String())
	}
	ids := make([]string, 0, len(payload.Sessions))
	for _, session := range payload.Sessions {
		ids = append(ids, session.ID)
	}
	sort.Strings(ids)
	return ids
}

func TestSearchSessionsAcrossTitlePathAndID(t *testing.T) {
	// Titles: codex "修复登录按钮" (CJK), claude "Fix Login Button" (Latin),
	// both in different parents but the same basename "app".
	s := searchServer(t, t.TempDir())

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "title substring cjk", query: "登录", want: []string{testID}},
		{name: "title latin case insensitive", query: "fix LOGIN", want: []string{claudeTestID}},
		{name: "trimmed query", query: "  login  ", want: []string{claudeTestID}},
		{name: "native working path substring", query: "beta", want: []string{claudeTestID}},
		{name: "native working path case insensitive", query: "ALPHA", want: []string{testID}},
		{name: "native id prefix", query: strings.ToUpper(claudeTestID[:8]), want: []string{claudeTestID}},
		{name: "native id middle", query: testID[9:13], want: []string{testID}},
		{name: "no match", query: "没有这个会话", want: []string{}},
		{name: "blank query returns all", query: "   ", want: []string{testID, claudeTestID}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := searchIDs(t, s, c.query)
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Fatalf("q=%q: got %v want %v", c.query, got, c.want)
			}
		})
	}

	// A miss must encode an array, so the UI can render an empty state without
	// treating it as an error.
	w := serve(t, s, "GET", "/api/sessions?q=nothing-matches", "127.0.0.1:7433", "", "", "", "")
	if got := strings.TrimSpace(w.Body.String()); got != `{"repositories":[],"sessions":[]}` {
		t.Fatalf("search miss body = %q", got)
	}

	// Project grouping keys off the complete native cwd: the two "app" roots
	// stay separate instead of colliding on their shared basename.
	listed := getSessionList(t, s)
	projects := map[string]string{}
	for _, session := range listed.Sessions {
		projects[session.ID] = session.Project
	}
	if projects[testID] == projects[claudeTestID] {
		t.Fatalf("different cwd values collapsed into one project: %v", projects)
	}
	for id, project := range projects {
		if filepath.Base(project) != "app" {
			t.Fatalf("project %q for %s is not the native cwd", project, id)
		}
	}
	if !strings.HasSuffix(projects[testID], filepath.Join("alpha", "app")) ||
		!strings.HasSuffix(projects[claudeTestID], filepath.Join("beta", "app")) {
		t.Fatalf("projects must keep the full native cwd: %v", projects)
	}
}

func TestSearchUsesManagedTitlesAndReturnsHiddenMatches(t *testing.T) {
	dataDir := t.TempDir()
	s := searchServer(t, dataDir)
	key := sessions.Key("codex", testID)

	// The searchable title is the displayed one, including a stored display
	// name override.
	w := serve(t, s, "PATCH", "/api/sessions/"+key, "127.0.0.1:7433", "", "",
		"application/json", `{"title":"发布脚本","hidden":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH: %d %s", w.Code, w.Body.String())
	}
	if got := searchIDs(t, s, "发布脚本"); strings.Join(got, ",") != testID {
		t.Fatalf("managed title is not searchable: %v", got)
	}

	// Hidden sessions still match: the server searches the whole catalog and
	// the UI decides which view may show them. Hiding a session must not
	// silently drop it from the API result.
	if got := searchIDs(t, s, "发布脚本"); strings.Join(got, ",") != testID {
		t.Fatalf("hidden session must remain a title match: %v", got)
	}
	if got := searchIDs(t, s, "alpha"); strings.Join(got, ",") != testID {
		t.Fatalf("hidden session must remain a path match: %v", got)
	}
	if got := searchIDs(t, s, claudeTestID[9:13]); strings.Join(got, ",") != claudeTestID {
		t.Fatalf("visible session lost its id match: %v", got)
	}
}

func TestLocalAccessBoundary(t *testing.T) {
	codexHome := t.TempDir()
	writeCodexTranscript(t, codexHome, t.TempDir())
	s := testServer(t, codexHome)

	cases := []struct {
		name, method, path, host, origin, secFetchSite, contentType, body string
		want                                                              int
	}{
		{name: "loopback host", method: "GET", path: "/api/sessions", host: "127.0.0.1:7433", want: 200},
		{name: "localhost host", method: "GET", path: "/api/sessions", host: "localhost:7433", want: 200},
		{name: "non-loopback host", method: "GET", path: "/api/sessions", host: "evil.example:7433", want: 403},
		{name: "non-loopback host on static", method: "GET", path: "/", host: "192.168.1.2:7433", want: 403},
		{name: "cross-site fetch", method: "GET", path: "/api/sessions", host: "127.0.0.1:7433", secFetchSite: "cross-site", want: 403},
		{name: "same-site fetch", method: "GET", path: "/api/sessions", host: "127.0.0.1:7433", secFetchSite: "same-site", want: 403},
		{name: "same-origin fetch", method: "GET", path: "/api/sessions", host: "127.0.0.1:7433", secFetchSite: "same-origin", want: 200},
		{name: "foreign origin", method: "POST", path: "/api/refresh", host: "127.0.0.1:7433", origin: "https://evil.example", contentType: "application/json", body: "{}", want: 403},
		{name: "foreign port origin", method: "POST", path: "/api/refresh", host: "127.0.0.1:7433", origin: "http://127.0.0.1:9999", contentType: "application/json", body: "{}", want: 403},
		{name: "same origin", method: "POST", path: "/api/refresh", host: "127.0.0.1:7433", origin: "http://127.0.0.1:7433", contentType: "application/json", body: "{}", want: 200},
		{name: "plain text post", method: "POST", path: "/api/refresh", host: "127.0.0.1:7433", contentType: "text/plain", body: "{}", want: 415},
		{name: "missing content type", method: "POST", path: "/api/refresh", host: "127.0.0.1:7433", body: "{}", want: 415},
		{name: "form post", method: "POST", path: "/api/refresh", host: "127.0.0.1:7433", contentType: "application/x-www-form-urlencoded", body: "a=b", want: 415},
		{name: "unknown api", method: "GET", path: "/api/does-not-exist", host: "127.0.0.1:7433", want: 404},
		{name: "static asset", method: "GET", path: "/", host: "127.0.0.1:7433", want: 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := serve(t, s, c.method, c.path, c.host, c.origin, c.secFetchSite, c.contentType, c.body)
			if w.Code != c.want {
				t.Fatalf("%s %s host=%s origin=%s sfs=%s ct=%s: got %d want %d body=%s",
					c.method, c.path, c.host, c.origin, c.secFetchSite, c.contentType, w.Code, c.want, w.Body.String())
			}
			if w.Code == 403 || w.Code == 415 || w.Code == 404 {
				var failure map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || failure["error"] == "" {
					t.Fatalf("error response is not the shared JSON shape: %q (%v)", w.Body.String(), err)
				}
			}
		})
	}
}

func TestRefreshEndpointScansReadOnly(t *testing.T) {
	codexHome := t.TempDir()
	s := testServer(t, codexHome)

	w := serve(t, s, "GET", "/api/sessions", "127.0.0.1:7433", "", "", "", "")
	if got := strings.TrimSpace(w.Body.String()); got != `{"repositories":[],"sessions":[]}` {
		t.Fatalf("empty catalog must encode an array, got %q", got)
	}

	cwd := t.TempDir()
	path := writeCodexTranscript(t, codexHome, cwd)
	before := hashFile(t, path)

	w = serve(t, s, "POST", "/api/refresh", "127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != 200 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
	}
	var refreshed struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refreshed); err != nil {
		t.Fatal(err)
	}
	if refreshed.Warnings == nil {
		t.Fatal("warnings must encode as an array, not null")
	}

	w = serve(t, s, "GET", "/api/sessions", "127.0.0.1:7433", "", "", "", "")
	var payload struct {
		Sessions []sessions.Session `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Sessions) != 1 || payload.Sessions[0].CWD != cwd {
		t.Fatalf("refresh did not surface the native transcript: %+v", payload.Sessions)
	}
	if after := hashFile(t, path); after != before {
		t.Fatal("scanning through the API changed native transcript bytes")
	}
}

func TestHosts(t *testing.T) {
	hosts := Hosts("0")
	for _, want := range []string{"127.0.0.1:0", "localhost:0"} {
		if !hosts[want] {
			t.Errorf("missing allowed host %q in %v", want, hosts)
		}
	}
	for _, reject := range []string{"0.0.0.0:0", "evil.example:0", ""} {
		if hosts[reject] {
			t.Errorf("host %q must not be allowed", reject)
		}
	}
}

func hashFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// listFiles returns every regular file below root as a slash-separated
// relative path, used to prove no sidecar files appear next to native data.
func listFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

type sessionList struct {
	Sessions      []sessions.Session `json:"sessions"`
	MetadataError string             `json:"metadataError"`
}

func getSessionList(t *testing.T, s *Server) sessionList {
	t.Helper()
	w := serve(t, s, "GET", "/api/sessions", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions: %d %s", w.Code, w.Body.String())
	}
	var payload sessionList
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode sessions: %v (%s)", err, w.Body.String())
	}
	return payload
}

func TestPatchSessionAttributesPersistAcrossRestart(t *testing.T) {
	codexHome := t.TempDir()
	dataDir := t.TempDir()
	cwd := t.TempDir()
	path := writeCodexTranscript(t, codexHome, cwd)
	nativeBefore := hashFile(t, path)
	nativeFilesBefore := listFiles(t, codexHome)
	key := sessions.Key("codex", testID)

	s := testServerWithData(t, codexHome, dataDir)
	w := serve(t, s, "PATCH", "/api/sessions/"+key, "127.0.0.1:7433", "", "",
		"application/json", `{"title":"  我的会话  ","favorite":true,"hidden":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH: %d %s", w.Code, w.Body.String())
	}
	var updated sessions.Session
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Key != key || updated.Title != "我的会话" || !updated.Favorite || !updated.Hidden {
		t.Fatalf("PATCH must return the updated session: %+v", updated)
	}

	// Reads see the managed values, without changing the native row identity.
	listed := getSessionList(t, s)
	if len(listed.Sessions) != 1 {
		t.Fatalf("sessions = %+v", listed.Sessions)
	}
	got := listed.Sessions[0]
	if got.Title != "我的会话" || !got.Favorite || !got.Hidden {
		t.Fatalf("list did not apply attributes: %+v", got)
	}
	if got.ID != testID || got.CWD != cwd || got.Agent != "codex" {
		t.Fatalf("attributes must not alter native fields: %+v", got)
	}

	// Partial updates keep the fields that were omitted.
	w = serve(t, s, "PATCH", "/api/sessions/"+key, "127.0.0.1:7433", "", "",
		"application/json", `{"favorite":false}`)
	if w.Code != http.StatusOK {
		t.Fatalf("partial PATCH: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Title != "我的会话" || updated.Favorite || !updated.Hidden {
		t.Fatalf("partial PATCH overwrote omitted fields: %+v", updated)
	}

	// Recreate catalog + metadata store from the same data dir: a restart.
	restarted := testServerWithData(t, codexHome, dataDir)
	listed = getSessionList(t, restarted)
	if len(listed.Sessions) != 1 {
		t.Fatalf("sessions after restart = %+v", listed.Sessions)
	}
	got = listed.Sessions[0]
	if got.Title != "我的会话" || got.Favorite || !got.Hidden {
		t.Fatalf("attributes did not survive a restart: %+v", got)
	}

	// A stored title is an override; clearing it restores the native title.
	w = serve(t, restarted, "PATCH", "/api/sessions/"+key, "127.0.0.1:7433", "", "",
		"application/json", `{"title":"   "}`)
	if w.Code != http.StatusOK {
		t.Fatalf("clear title: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Title != "修复登录按钮" || updated.Favorite || !updated.Hidden {
		t.Fatalf("empty title must clear only the override: %+v", updated)
	}

	// The entire flow left native records byte-identical and sidecar-free.
	if after := hashFile(t, path); after != nativeBefore {
		t.Fatal("PATCH changed native transcript bytes")
	}
	if after := listFiles(t, codexHome); strings.Join(after, ",") != strings.Join(nativeFilesBefore, ",") {
		t.Fatalf("native home gained or lost files: before %v after %v", nativeFilesBefore, after)
	}
}

func TestPatchSessionValidation(t *testing.T) {
	codexHome := t.TempDir()
	writeCodexTranscript(t, codexHome, t.TempDir())
	s := testServer(t, codexHome)
	key := sessions.Key("codex", testID)

	cases := []struct {
		name, key, contentType, body string
		want                         int
	}{
		{name: "unknown key", key: "deadbeef", contentType: "application/json", body: `{"title":"x"}`, want: 404},
		{name: "invalid json", key: key, contentType: "application/json", body: `{"title":`, want: 400},
		{name: "unknown field", key: key, contentType: "application/json", body: `{"colour":"red"}`, want: 400},
		{name: "title too long", key: key, contentType: "application/json",
			body: `{"title":"` + strings.Repeat("字", 201) + `"}`, want: 400},
		{name: "non json", key: key, contentType: "text/plain", body: `{"title":"x"}`, want: 415},
		{name: "form", key: key, contentType: "application/x-www-form-urlencoded", body: "title=x", want: 415},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := serve(t, s, "PATCH", "/api/sessions/"+c.key, "127.0.0.1:7433", "", "", c.contentType, c.body)
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, c.want, w.Body.String())
			}
			var failure map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || failure["error"] == "" {
				t.Fatalf("error must use the shared Chinese JSON shape: %q", w.Body.String())
			}
		})
	}

	// A 200-rune title is accepted; trimming happens before the limit.
	w := serve(t, s, "PATCH", "/api/sessions/"+key, "127.0.0.1:7433", "", "",
		"application/json", `{"title":"  `+strings.Repeat("字", 200)+`  "}`)
	if w.Code != http.StatusOK {
		t.Fatalf("200-rune title rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestCorruptMetadataServesCatalogButRejectsWrites(t *testing.T) {
	codexHome := t.TempDir()
	dataDir := t.TempDir()
	cwd := t.TempDir()
	path := writeCodexTranscript(t, codexHome, cwd)
	nativeBefore := hashFile(t, path)
	key := sessions.Key("codex", testID)

	metadataPath := filepath.Join(dataDir, "metadata.json")
	corrupt := []byte(`{"broken": `)
	if err := os.WriteFile(metadataPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	// Startup succeeds and the read-only catalog still works.
	s := testServerWithData(t, codexHome, dataDir)
	listed := getSessionList(t, s)
	if len(listed.Sessions) != 1 || listed.Sessions[0].ID != testID {
		t.Fatalf("catalog must keep working with corrupt metadata: %+v", listed.Sessions)
	}
	if !strings.Contains(listed.MetadataError, "损坏") {
		t.Fatalf("UI banner must receive a clear Chinese warning, got %q", listed.MetadataError)
	}
	if listed.Sessions[0].Favorite || listed.Sessions[0].Hidden {
		t.Fatalf("corrupt metadata must not invent attributes: %+v", listed.Sessions[0])
	}

	// Writes are refused with a readable error and never reset the file.
	w := serve(t, s, "PATCH", "/api/sessions/"+key, "127.0.0.1:7433", "", "",
		"application/json", `{"title":"不应写入"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("PATCH on corrupt metadata: %d %s", w.Code, w.Body.String())
	}
	var failure map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || failure["error"] == "" {
		t.Fatalf("rejection must be readable JSON: %q", w.Body.String())
	}
	raw, err := os.ReadFile(metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(corrupt) {
		t.Fatalf("corrupt metadata was overwritten: %q", raw)
	}
	if after := hashFile(t, path); after != nativeBefore {
		t.Fatal("native transcript changed while metadata was corrupt")
	}

	// Once the user repairs the file, the banner clears and writes resume.
	fixed := []byte(`{"` + key + `": {"title": "修复后的名称", "favorite": false, "hidden": false}}`)
	if err := os.WriteFile(metadataPath, fixed, 0o600); err != nil {
		t.Fatal(err)
	}
	listed = getSessionList(t, s)
	if listed.MetadataError != "" {
		t.Fatalf("banner must clear after repair: %q", listed.MetadataError)
	}
	if listed.Sessions[0].Title != "修复后的名称" {
		t.Fatalf("repaired metadata not applied: %+v", listed.Sessions[0])
	}
	w = serve(t, s, "PATCH", "/api/sessions/"+key, "127.0.0.1:7433", "", "",
		"application/json", `{"favorite":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("writes must resume after repair: %d %s", w.Code, w.Body.String())
	}
	listed = getSessionList(t, s)
	if !listed.Sessions[0].Favorite || listed.Sessions[0].Title != "修复后的名称" {
		t.Fatalf("post-repair attributes wrong: %+v", listed.Sessions[0])
	}
}
