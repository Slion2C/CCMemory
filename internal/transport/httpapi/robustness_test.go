package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"agentrepo/internal/agentcatalog"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/testsupport"
	"agentrepo/internal/testsupport/legacyjson"
)

// robustnessServer creates a server without scanning, so tests can decide
// exactly when the first full scan happens.
func robustnessServer(t *testing.T, roots []sessions.Root) *Server {
	t.Helper()
	metadata, err := legacyjson.OpenMetadata(t.TempDir())
	if err != nil {
		t.Fatalf("open metadata: %v", err)
	}
	return &Server{
		Sessions:     legacyjson.Legacy{Adapters: agentcatalog.Default().Transcripts(), Catalog: testsupport.NewCatalog(roots), Metadata: metadata},
		Assets:       fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}},
		AllowedHosts: Hosts("7433"),
	}
}

// writeRawLines writes an arbitrary native JSONL file.
func writeRawLines(t *testing.T, home, rel string, lines ...string) string {
	t.Helper()
	path := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func jsonLine(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func codexMetaLine(t *testing.T, id, cwd string) string {
	t.Helper()
	return jsonLine(t, map[string]any{
		"type": "session_meta", "payload": map[string]any{"id": id, "cwd": cwd},
	})
}

func codexMessageLine(t *testing.T, role, text string) string {
	t.Helper()
	block := "input_text"
	if role == "assistant" {
		block = "output_text"
	}
	return jsonLine(t, map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"type": "message", "role": role,
			"content": []any{map[string]string{"type": block, "text": text}},
		},
	})
}

func claudeMetaLine(t *testing.T, id, cwd string) string {
	t.Helper()
	return jsonLine(t, map[string]any{
		"type": "user", "sessionId": id, "cwd": cwd, "isSidechain": false,
		"message": map[string]any{"role": "user", "content": "Claude 基线记录"},
	})
}

type warningDetail struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

type refreshPayload struct {
	Warnings       []string        `json:"warnings"`
	WarningDetails []warningDetail `json:"warningDetails"`
}

func refresh(t *testing.T, s *Server) refreshPayload {
	t.Helper()
	w := serve(t, s, "POST", "/api/refresh", "127.0.0.1:7433", "", "", "application/json", "{}")
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/refresh: %d %s", w.Code, w.Body.String())
	}
	var payload refreshPayload
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode refresh: %v (%s)", err, w.Body.String())
	}
	if payload.Warnings == nil || payload.WarningDetails == nil {
		t.Fatalf("warnings and warningDetails must encode as arrays: %s", w.Body.String())
	}
	return payload
}

// TestMixedNativeDataIsVisibleAndHarmless drives the public API over a
// directory that mixes valid, corrupt, truncated, unknown, oversized, non-UUID
// and unsupported-format files. The valid sessions stay listable and every bad
// condition is reported with HTTP 200 instead of breaking the request.
func TestMixedNativeDataIsVisibleAndHarmless(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	cwd := t.TempDir()

	// Valid sessions for both Agent formats.
	writeCodexTranscript(t, codexHome, cwd)
	writeClaudeTranscript(t, claudeHome, cwd)

	corruptID := "aaaaaaaa-1111-4111-8111-111111111111"
	unknownID := "bbbbbbbb-2222-4222-8222-222222222222"
	truncatedID := "cccccccc-3333-4333-8333-333333333333"
	oversizedID := "dddddddd-4444-4444-8444-444444444444"
	invalidID := "not-a-uuid"
	deeper := "sessions/2026/10/28"

	writeRawLines(t, codexHome, deeper+"/corrupt.jsonl",
		codexMetaLine(t, corruptID, cwd),
		codexMessageLine(t, "user", "损坏之前的记录"),
		"not json at all",
		codexMessageLine(t, "assistant", "损坏之后的记录"))
	writeRawLines(t, codexHome, deeper+"/unknown.jsonl",
		codexMetaLine(t, unknownID, cwd),
		jsonLine(t, map[string]any{"type": "future-record", "payload": map[string]any{}}),
		codexMessageLine(t, "user", "未知记录旁边的记录"))
	writeRawLines(t, codexHome, deeper+"/truncated.jsonl",
		codexMetaLine(t, truncatedID, cwd),
		`{"type":"response_item","payload":`)
	writeRawLines(t, codexHome, deeper+"/oversized.jsonl",
		codexMetaLine(t, oversizedID, cwd),
		codexMessageLine(t, "user", "超大记录 "+strings.Repeat("x", 3<<20)))
	writeRawLines(t, codexHome, deeper+"/invalid-id.jsonl",
		codexMetaLine(t, invalidID, cwd),
		codexMessageLine(t, "user", "非 UUID 记录"))
	// An unsupported file format in the native tree must be ignored silently.
	if err := os.WriteFile(filepath.Join(codexHome, "sessions", "2026", "10", "28", "notes.txt"),
		[]byte("not jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := robustnessServer(t, []sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
	})

	payload := refresh(t, s)
	kinds := map[string]bool{}
	for _, detail := range payload.WarningDetails {
		kinds[detail.Kind] = true
	}
	for _, want := range []string{"corrupt", "truncated", "unsupported", "invalid_id"} {
		if !kinds[want] {
			t.Errorf("refresh missing warning kind %q in %+v", want, payload.WarningDetails)
		}
	}
	joined := strings.Join(payload.Warnings, "\n")
	for _, want := range []string{"损坏", "截断", "暂不支持", "不是 UUID"} {
		if !strings.Contains(joined, want) {
			t.Errorf("refresh warnings missing %q:\n%s", want, joined)
		}
	}

	// The session list is HTTP 200 and still contains every readable session;
	// only the non-UUID identity is excluded.
	w := serve(t, s, "GET", "/api/sessions", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions: %d %s", w.Code, w.Body.String())
	}
	var listed struct {
		Sessions []sessions.Session `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, session := range listed.Sessions {
		ids[session.ID] = true
	}
	for _, want := range []string{testID, claudeTestID, corruptID, unknownID, truncatedID, oversizedID} {
		if !ids[want] {
			t.Errorf("readable session %s missing from the list: %+v", want, listed.Sessions)
		}
	}
	if ids[invalidID] {
		t.Errorf("non-UUID session leaked into the list: %+v", listed.Sessions)
	}

	// Reading history of a file with broken records still succeeds and reports
	// the same classified warnings.
	badKey := sessions.Key("codex", corruptID)
	w = serve(t, s, "GET", "/api/sessions/"+badKey+"/history", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("history of a damaged session: %d %s", w.Code, w.Body.String())
	}
	var history sessions.History
	if err := json.Unmarshal(w.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(history.Warnings, "\n"), "损坏") {
		t.Fatalf("history must warn about its corrupt record: %+v", history.Warnings)
	}
	if len(history.WarningDetails) == 0 {
		t.Fatal("history must expose warningDetails")
	}

	// The valid transcript is readable too.
	validKey := sessions.Key("codex", testID)
	w = serve(t, s, "GET", "/api/sessions/"+validKey+"/history", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("history of the valid session: %d %s", w.Code, w.Body.String())
	}
}

type treeSnapshot struct {
	files  []string
	hashes map[string]string
}

func snapshotTree(t *testing.T, root string) treeSnapshot {
	t.Helper()
	snapshot := treeSnapshot{files: listFiles(t, root), hashes: map[string]string{}}
	sort.Strings(snapshot.files)
	for _, rel := range snapshot.files {
		snapshot.hashes[rel] = hashFile(t, filepath.Join(root, filepath.FromSlash(rel)))
	}
	return snapshot
}

// TestFullApiFlowIsReadOnlyForBothAgents hashes every native file, including a
// warned-but-untouched unsupported format, before a full scan, refresh, list
// and history read, then asserts byte equality and an identical directory
// listing (no sidecars).
func TestFullApiFlowIsReadOnlyForBothAgents(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	cwd := t.TempDir()

	writeCodexTranscript(t, codexHome, cwd)
	if err := os.WriteFile(filepath.Join(codexHome, "session_index.jsonl"),
		[]byte(`{"id":"`+testID+`","thread_name":"原生标题"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A valid identity with a record type this release does not support: it is
	// warned about and must still be left byte-identical.
	unsupportedID := "eeeeeeee-5555-4555-8555-555555555555"
	writeRawLines(t, codexHome, "sessions/2026/10/28/future.jsonl",
		codexMetaLine(t, unsupportedID, cwd),
		jsonLine(t, map[string]any{"type": "future-record", "payload": map[string]any{}}),
		codexMessageLine(t, "user", "未来格式会话"))
	writeClaudeTranscript(t, claudeHome, cwd)
	claudeUnsupportedID := "ffffffff-6666-4666-8666-666666666666"
	writeRawLines(t, claudeHome, "projects/D--work/future.jsonl",
		claudeMetaLine(t, claudeUnsupportedID, cwd),
		jsonLine(t, map[string]any{"type": "future-event"}))
	// A file in an unsupported format is matched only if it is JSONL; this one
	// is outside the adapter's transcript layout and must be ignored.
	if err := os.WriteFile(filepath.Join(claudeHome, "projects", "D--work", "notes.json"),
		[]byte(`{"not":"a transcript"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	codexBefore := snapshotTree(t, codexHome)
	claudeBefore := snapshotTree(t, claudeHome)

	s := robustnessServer(t, []sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
	})

	// Full scan through the public API.
	payload := refresh(t, s)
	if len(payload.Warnings) == 0 {
		t.Fatal("expected warnings for the unsupported-format fixtures")
	}
	// Listing and a second, cached refresh both read the same native tree.
	getSessionList(t, s)
	refresh(t, s)

	// Read history for every listed session.
	list := getSessionList(t, s)
	if len(list.Sessions) != 4 {
		t.Fatalf("want 4 readable sessions, got %+v", list.Sessions)
	}
	for _, session := range list.Sessions {
		w := serve(t, s, "GET", "/api/sessions/"+session.Key+"/history",
			"127.0.0.1:7433", "", "", "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("history for %s/%s: %d %s", session.Agent, session.ID, w.Code, w.Body.String())
		}
	}

	codexAfter := snapshotTree(t, codexHome)
	claudeAfter := snapshotTree(t, claudeHome)
	for name, pair := range map[string][2]treeSnapshot{
		"codex":  {codexBefore, codexAfter},
		"claude": {claudeBefore, claudeAfter},
	} {
		if strings.Join(pair[0].files, "\x00") != strings.Join(pair[1].files, "\x00") {
			t.Fatalf("%s directory listing changed: before %v after %v", name, pair[0].files, pair[1].files)
		}
		for rel, before := range pair[0].hashes {
			if after := pair[1].hashes[rel]; after != before {
				t.Fatalf("%s file %s changed during the API flow", name, rel)
			}
		}
	}
}

// TestUnsupportedAgentHomeIsReported keeps a misconfigured Agent harmless.
func TestUnsupportedAgentHomeIsReported(t *testing.T) {
	s := robustnessServer(t, []sessions.Root{{Agent: "mystery", Home: t.TempDir()}})
	payload := refresh(t, s)
	if len(payload.WarningDetails) != 1 || payload.WarningDetails[0].Kind != "unsupported_agent" {
		t.Fatalf("unexpected warnings: %+v", payload.WarningDetails)
	}
	if !strings.Contains(payload.Warnings[0], "mystery") {
		t.Fatalf("warning must name the Agent: %+v", payload.Warnings)
	}
	if list := getSessionList(t, s); len(list.Sessions) != 0 {
		t.Fatalf("unsupported Agent must not produce sessions: %+v", list.Sessions)
	}
}
