package sessionfs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	sessions "agentrepo/internal/sessions"
)

const (
	codexID  = "11111111-1111-4111-8111-111111111111"
	otherID  = "22222222-2222-4222-8222-222222222222"
	claudeID = "33333333-3333-4333-8333-333333333333"
)

// writeCodexSession writes a synthetic native Codex transcript and returns its path.
func writeCodexSession(t *testing.T, home, rel, id, cwd string, lines ...any) string {
	t.Helper()
	path := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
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

func codexMeta(id, cwd string) any {
	return map[string]any{
		"timestamp": "2026-10-28T09:00:00Z",
		"type":      "session_meta",
		"payload":   map[string]any{"id": id, "cwd": cwd, "originator": "codex_cli_rs"},
	}
}

func codexMessage(role, text string) any {
	blockType := "input_text"
	if role == "assistant" {
		blockType = "output_text"
	}
	return map[string]any{
		"timestamp": "2026-10-28T09:00:01Z",
		"type":      "response_item",
		"payload": map[string]any{
			"type":    "message",
			"role":    role,
			"content": []any{map[string]string{"type": blockType, "text": text}},
		},
	}
}

// writeClaudeSession writes a synthetic native Claude transcript and returns its path.
func writeClaudeSession(t *testing.T, home, rel, id, cwd string, lines ...any) string {
	t.Helper()
	path := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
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

func claudeLine(typ, id, cwd string) map[string]any {
	return map[string]any{
		"type":        typ,
		"sessionId":   id,
		"cwd":         cwd,
		"isSidechain": false,
		"timestamp":   "2026-10-28T09:00:01Z",
	}
}

// claudeUser writes a user turn whose message.content is a text block array.
func claudeUser(id, cwd, text string) map[string]any {
	line := claudeLine("user", id, cwd)
	line["message"] = map[string]any{
		"role":    "user",
		"content": []any{map[string]string{"type": "text", "text": text}},
	}
	return line
}

// claudeUserPlain writes a user turn whose message.content is a plain string.
func claudeUserPlain(id, cwd, text string) map[string]any {
	line := claudeLine("user", id, cwd)
	line["message"] = map[string]any{"role": "user", "content": text}
	return line
}

func claudeAssistant(id, cwd, text string) map[string]any {
	line := claudeLine("assistant", id, cwd)
	line["message"] = map[string]any{"role": "assistant", "content": text}
	return line
}

func claudeSummary(id, text string) map[string]any {
	return map[string]any{
		"type":      "summary",
		"sessionId": id,
		"summary":   text,
	}
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestScanCodexSessionsListFields(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	path := writeCodexSession(t, home, "sessions/2026/10/28/rollout-one.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", "<environment_context>synthetic</environment_context>"),
		codexMessage("user", "修复登录按钮的提交校验"),
		codexMessage("assistant", "好的，我先定位表单组件。"),
	)
	// A second, newer transcript to prove ordering and dedup by native identity.
	time.Sleep(10 * time.Millisecond)
	writeCodexSession(t, home, "sessions/2026/10/29/rollout-two.jsonl", otherID, `D:\work\other`,
		codexMeta(otherID, `D:\work\other`),
		codexMessage("user", "整理发布说明"),
	)

	before := sha256File(t, path)
	catalog := newCatalogForTest([]sessions.Root{{Agent: "codex", Home: home}})
	items, warnings := catalog.Refresh()
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(items) != 2 {
		t.Fatalf("want 2 sessions, got %d: %+v", len(items), items)
	}
	// Newest first.
	if items[0].ID != otherID || items[1].ID != codexID {
		t.Fatalf("unexpected order: %s then %s", items[0].ID, items[1].ID)
	}

	got, ok := catalog.Get(sessions.Key("codex", codexID))
	if !ok {
		t.Fatal("session not addressable by stable key")
	}
	want := sessions.Session{
		Key:      sessions.Key("codex", codexID),
		ID:       codexID,
		Agent:    "codex",
		Title:    "修复登录按钮的提交校验",
		CWD:      work,
		Project:  work,
		Favorite: false,
		Hidden:   false,
	}
	if got.Key != want.Key || got.ID != want.ID || got.Agent != want.Agent ||
		got.Title != want.Title || got.CWD != want.CWD || got.Project != want.Project ||
		got.Favorite != want.Favorite || got.Hidden != want.Hidden {
		t.Fatalf("unexpected session:\n got %+v\nwant %+v", got, want)
	}
	if got.Size <= 0 {
		t.Fatalf("size not reported: %+v", got)
	}
	if got.Updated.IsZero() || time.Since(got.Updated) > 5*time.Minute {
		t.Fatalf("updated not derived from native mtime: %+v", got.Updated)
	}
	if got.Updated.Format(time.RFC3339) == "" {
		t.Fatal("updated is not RFC3339 serializable")
	}

	// Scanning must be strictly read-only.
	if after := sha256File(t, path); after != before {
		t.Fatal("native transcript bytes changed during scan")
	}
	if st, err := os.Stat(path); err != nil || st.ModTime().IsZero() {
		t.Fatalf("native transcript stat failed: %v", err)
	}
}

func TestScanListsClaudeAndCodexSessions(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	codexWork := t.TempDir()
	claudeWork := t.TempDir()

	codexPath := writeCodexSession(t, codexHome, "sessions/2026/10/28/rollout.jsonl", codexID, codexWork,
		codexMeta(codexID, codexWork),
		codexMessage("user", "Codex 会话标题"),
	)
	// A Claude transcript uses the projects/<slug>/<uuid>.jsonl layout. The
	// optional summary record is a recognised native record, not a warning.
	time.Sleep(10 * time.Millisecond)
	claudePath := writeClaudeSession(t, claudeHome, "projects/D--work-app/"+claudeID+".jsonl", claudeID, claudeWork,
		claudeUser(claudeID, claudeWork, "Claude 块数组标题"),
		claudeAssistant(claudeID, claudeWork, "好的，我来处理。"),
		claudeSummary(claudeID, "旧版本写入的摘要记录"),
	)

	codexBefore := sha256File(t, codexPath)
	claudeBefore := sha256File(t, claudePath)

	catalog := newCatalogForTest([]sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
	})
	items, warnings := catalog.Refresh()
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(items) != 2 {
		t.Fatalf("want both agents in one list, got %d: %+v", len(items), items)
	}
	if items[0].ID != claudeID || items[1].ID != codexID {
		t.Fatalf("unexpected order: %s then %s", items[0].ID, items[1].ID)
	}

	got, ok := catalog.Get(sessions.Key("claude", claudeID))
	if !ok {
		t.Fatal("claude session not addressable by stable key")
	}
	if got.Agent != "claude" || got.ID != claudeID {
		t.Fatalf("unexpected identity: %+v", got)
	}
	if got.Title != "Claude 块数组标题" {
		t.Fatalf("title = %q", got.Title)
	}
	if got.CWD != claudeWork || got.Project != claudeWork {
		t.Fatalf("paths must be raw and grouped by cwd: %+v", got)
	}
	if got.Size <= 0 {
		t.Fatalf("size not reported: %+v", got)
	}
	if got.Updated.IsZero() || time.Since(got.Updated) > 5*time.Minute {
		t.Fatalf("updated not derived from native mtime: %+v", got)
	}

	// Both native trees must be untouched byte for byte.
	if after := sha256File(t, claudePath); after != claudeBefore {
		t.Fatal("claude transcript bytes changed during scan")
	}
	if after := sha256File(t, codexPath); after != codexBefore {
		t.Fatal("codex transcript bytes changed during scan")
	}
}

func TestScanWarnsOnUnsupportedAndCorruptRecords(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	work := t.TempDir()
	unknownID := "44444444-4444-4444-8444-444444444444"
	corruptID := "55555555-5555-4555-8555-555555555555"

	// A clean Claude session must stay listed no matter what other files do.
	writeClaudeSession(t, claudeHome, "projects/D--work-app/"+claudeID+".jsonl", claudeID, work,
		claudeUser(claudeID, work, "不受影响的会话"),
	)
	// A record type this release does not know about is a warning, not a crash.
	writeClaudeSession(t, claudeHome, "projects/D--work-app/"+unknownID+".jsonl", unknownID, work,
		claudeUser(unknownID, work, "含未知事件的会话"),
		map[string]any{"type": "mystery-event", "sessionId": unknownID, "cwd": work},
	)
	// Malformed JSON is reported as corrupt data, distinct from unsupported.
	corruptPath := filepath.Join(claudeHome, "projects", "D--work-app", corruptID+".jsonl")
	clean, err := json.Marshal(claudeUser(corruptID, work, "损坏之外的记录"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, append(clean, []byte("\nnot json at all\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	// Codex uses the same warning taxonomy for unknown records.
	writeCodexSession(t, codexHome, "sessions/2026/10/28/future.jsonl", otherID, work,
		codexMeta(otherID, work),
		codexMessage("user", "Codex 未知事件"),
		map[string]any{"type": "future-record", "payload": map[string]any{}},
	)

	catalog := newCatalogForTest([]sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
	})
	items, warnings := catalog.Refresh()
	if len(items) != 4 {
		t.Fatalf("warnings must not drop sessions, got %d: %+v", len(items), items)
	}
	if _, ok := catalog.Get(sessions.Key("claude", claudeID)); !ok {
		t.Fatal("clean claude session disappeared because of unrelated warnings")
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "暂不支持") || !strings.Contains(joined, "mystery-event") {
		t.Fatalf("unknown claude record must warn as unsupported, got:\n%s", joined)
	}
	if !strings.Contains(joined, "损坏") || !strings.Contains(joined, "无法解析") {
		t.Fatalf("malformed JSON must warn as corrupt, got:\n%s", joined)
	}
	// The two categories must be distinguishable in the warning text.
	if !strings.Contains(joined, "future-record") {
		t.Fatalf("unknown codex record must warn too, got:\n%s", joined)
	}
}

func TestScanExcludesClaudeSubagentAndSidechain(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	sidechainOnlyID := "66666666-6666-4666-8666-666666666666"

	// The main transcript starts with a sidechain (sub-agent) turn. It must not
	// become the session title or a listed conversation.
	sidechainTurn := claudeUser(claudeID, work, "子代理内部提问")
	sidechainTurn["isSidechain"] = true
	writeClaudeSession(t, home, "projects/D--work-app/"+claudeID+".jsonl", claudeID, work,
		sidechainTurn,
		claudeUser(claudeID, work, "主会话标题"),
	)
	// Claude stores Task sub-agent transcripts in a deeper directory.
	writeClaudeSession(t, home, "projects/D--work-app/"+claudeID+"/subagents/agent-abc.jsonl", otherID, work,
		claudeUser(otherID, work, "子代理会话"),
	)
	// A transcript made only of sidechain turns is a sub-agent conversation too.
	onlySidechain := claudeUser(sidechainOnlyID, work, "仅有子代理回合")
	onlySidechain["isSidechain"] = true
	writeClaudeSession(t, home, "projects/D--work-app/"+sidechainOnlyID+".jsonl", sidechainOnlyID, work, onlySidechain)

	catalog := newCatalogForTest([]sessions.Root{{Agent: "claude", Home: home}})
	items, warnings := catalog.Refresh()
	if len(items) != 1 || items[0].ID != claudeID {
		t.Fatalf("sub-agent transcripts must be excluded, got %+v", items)
	}
	if items[0].Title != "主会话标题" {
		t.Fatalf("sidechain turn leaked into the title: %q", items[0].Title)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
}

func TestScanSkipsCorruptAndUnsupportedFiles(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	writeCodexSession(t, home, "sessions/2026/10/28/good.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", "有效会话"),
	)
	// Corrupt first line, then a valid session later in the same file: no ID.
	corrupt := filepath.Join(home, "sessions", "2026", "10", "28", "corrupt.jsonl")
	if err := os.WriteFile(corrupt, []byte("not json\n{\"type\":\"response_item\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Sub-agent transcripts are not part of the user-facing catalog.
	writeCodexSession(t, home, "sessions/2026/10/28/subagent.jsonl", otherID, work,
		map[string]any{
			"type":    "session_meta",
			"payload": map[string]any{"id": otherID, "cwd": work, "source": map[string]any{"subagent": "review"}},
		},
		codexMessage("user", "子代理任务"),
	)
	// Non-JSONL files and unsupported extensions are ignored.
	if err := os.WriteFile(filepath.Join(home, "sessions", "notes.txt"), []byte("ignore"), 0o600); err != nil {
		t.Fatal(err)
	}

	catalog := newCatalogForTest([]sessions.Root{{Agent: "codex", Home: home}})
	items, warnings := catalog.Refresh()
	if len(items) != 1 || items[0].ID != codexID {
		t.Fatalf("want only the valid codex session, got %+v", items)
	}
	// Missing native ID is reported as a warning, not a crash.
	if len(warnings) == 0 {
		t.Fatal("expected a warning for the transcript without a native id")
	}
}

// makeDirLink creates a directory link. Windows without Developer Mode denies
// os.Symlink, so a junction is used as the equivalent reparse-point fixture.
func makeDirLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if runtime.GOOS != "windows" {
		t.Skip("symlink unavailable on this system")
	}
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("directory link unavailable on this system: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
}

func TestScanDoesNotFollowDirectoryLinks(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	outside := t.TempDir()
	writeCodexSession(t, outside, "sessions/2026/10/28/external.jsonl", otherID, work,
		codexMeta(otherID, work),
		codexMessage("user", "外部链接会话"),
	)
	writeCodexSession(t, home, "sessions/2026/10/28/real.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", "真实会话"),
	)
	makeDirLink(t, outside, filepath.Join(home, "sessions", "linked"))

	catalog := newCatalogForTest([]sessions.Root{{Agent: "codex", Home: home}})
	items, _ := catalog.Refresh()
	if len(items) != 1 || items[0].ID != codexID {
		t.Fatalf("linked transcript trees must be ignored, got %+v", items)
	}
}

func TestScanRejectsLinkedRoot(t *testing.T) {
	realHome := t.TempDir()
	work := t.TempDir()
	writeCodexSession(t, realHome, "sessions/2026/10/28/real.jsonl", codexID, work,
		codexMeta(codexID, work), codexMessage("user", "真实会话"))
	linkHome := filepath.Join(t.TempDir(), "codex-home")
	makeDirLink(t, realHome, linkHome)

	catalog := newCatalogForTest([]sessions.Root{{Agent: "codex", Home: linkHome}})
	items, warnings := catalog.Refresh()
	if len(items) != 0 {
		t.Fatalf("linked root must not be followed, got %+v", items)
	}
	if len(warnings) == 0 {
		t.Fatal("expected a warning for the linked root")
	}
}

func TestClaudeScanDoesNotFollowDirectoryLinks(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	outside := t.TempDir()
	writeClaudeSession(t, outside, "projects/D--outside/"+otherID+".jsonl", otherID, work,
		claudeUser(otherID, work, "外部链接会话"),
	)
	writeClaudeSession(t, home, "projects/D--work-app/"+claudeID+".jsonl", claudeID, work,
		claudeUser(claudeID, work, "真实会话"),
	)
	makeDirLink(t, filepath.Join(outside, "projects"), filepath.Join(home, "projects", "linked"))

	catalog := newCatalogForTest([]sessions.Root{{Agent: "claude", Home: home}})
	items, _ := catalog.Refresh()
	if len(items) != 1 || items[0].ID != claudeID {
		t.Fatalf("linked transcript trees must be ignored for claude too, got %+v", items)
	}
}

func TestClaudeScanRejectsLinkedRoot(t *testing.T) {
	realHome := t.TempDir()
	work := t.TempDir()
	writeClaudeSession(t, realHome, "projects/D--work-app/"+claudeID+".jsonl", claudeID, work,
		claudeUser(claudeID, work, "真实会话"))
	linkHome := filepath.Join(t.TempDir(), "claude-home")
	makeDirLink(t, realHome, linkHome)

	catalog := newCatalogForTest([]sessions.Root{{Agent: "claude", Home: linkHome}})
	items, warnings := catalog.Refresh()
	if len(items) != 0 {
		t.Fatalf("linked claude root must not be followed, got %+v", items)
	}
	if len(warnings) == 0 {
		t.Fatal("expected a warning for the linked claude root")
	}
}

func TestNativeIndexTitleWins(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	writeCodexSession(t, home, "sessions/2026/10/28/rollout.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", "启发式标题"),
	)
	if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"),
		[]byte(`{"id":"`+codexID+`","thread_name":"原生标题"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog := newCatalogForTest([]sessions.Root{{Agent: "codex", Home: home}})
	if _, warnings := catalog.Refresh(); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	got, ok := catalog.Get(sessions.Key("codex", codexID))
	if !ok || got.Title != "原生标题" {
		t.Fatalf("native index title ignored: %+v", got)
	}
}

func TestRefreshKeepsResultsAndPicksUpChanges(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	writeCodexSession(t, home, "sessions/2026/10/28/one.jsonl", codexID, work,
		codexMeta(codexID, work), codexMessage("user", "第一个会话"))
	catalog := newCatalogForTest([]sessions.Root{{Agent: "codex", Home: home}})
	first, _ := catalog.Refresh()
	if len(first) != 1 {
		t.Fatalf("want 1 session, got %d", len(first))
	}
	// Listing without a refresh must not lose the cache.
	if listed := catalog.List(); len(listed) != 1 {
		t.Fatalf("cache lost between calls: %+v", listed)
	}

	writeCodexSession(t, home, "sessions/2026/10/29/two.jsonl", otherID, work,
		codexMeta(otherID, work), codexMessage("user", "第二个会话"))
	items, _ := catalog.Refresh()
	if len(items) != 2 {
		t.Fatalf("refresh did not pick up the new transcript: %+v", items)
	}
	keys := []string{items[0].Key, items[1].Key}
	sort.Strings(keys)
	if keys[0] == keys[1] {
		t.Fatal("distinct native sessions collided on the stable key")
	}
}

// TestScanMixedNativeDataKeepsValidSessions is the catalog-level half of the
// robustness guarantee: a directory containing every kind of bad native data
// still lists the readable sessions, excludes a non-UUID identity, and reports
// classified warnings instead of failing.
func TestScanMixedNativeDataKeepsValidSessions(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	work := t.TempDir()
	invalidID := "not-a-uuid"

	// A clean Codex session and a clean Claude session must remain visible.
	writeCodexSession(t, codexHome, "sessions/2026/10/28/good.jsonl", codexID, work,
		codexMeta(codexID, work), codexMessage("user", "有效 Codex 会话"))
	writeClaudeSession(t, claudeHome, "projects/D--work-app/"+claudeID+".jsonl", claudeID, work,
		claudeUser(claudeID, work, "有效 Claude 会话"))

	// A transcript with a valid identity but broken records is still listable;
	// the problems belong to its history, not to the catalog.
	writeCodexSession(t, codexHome, "sessions/2026/10/28/corrupt.jsonl", otherID, work,
		codexMeta(otherID, work),
		codexMessage("user", "损坏之外的记录"),
		map[string]any{"type": "future-record", "payload": map[string]any{}})
	path := filepath.Join(codexHome, "sessions", "2026", "10", "28", "corrupt.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("not json at all\n"); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	// A terminated but truncated JSON record is classified separately.
	truncatedID := "77777777-7777-4777-8777-777777777777"
	truncatedPath := filepath.Join(codexHome, "sessions", "2026", "10", "28", "truncated.jsonl")
	meta, err := json.Marshal(codexMeta(truncatedID, work))
	if err != nil {
		t.Fatal(err)
	}
	truncated := string(meta) + "\n" + `{"type":"response_item","payload":` + "\n"
	if err := os.WriteFile(truncatedPath, []byte(truncated), 0o600); err != nil {
		t.Fatal(err)
	}

	// A transcript with a syntactically valid but unsupported record type.
	unknownID := "88888888-8888-4888-8888-888888888888"
	writeCodexSession(t, codexHome, "sessions/2026/10/28/unknown.jsonl", unknownID, work,
		codexMeta(unknownID, work),
		map[string]any{"type": "future-record", "payload": map[string]any{}},
		codexMessage("user", "未知记录之外的记录"))

	// An oversized record (> history window) must not break the scan.
	oversizedID := "99999999-9999-4999-8999-999999999999"
	writeCodexSession(t, codexHome, "sessions/2026/10/28/oversized.jsonl", oversizedID, work,
		codexMeta(oversizedID, work),
		codexMessage("user", "超大记录 "+strings.Repeat("x", 3<<20)))

	// A native identity that is not a UUID cannot be resumed or addressed.
	writeCodexSession(t, codexHome, "sessions/2026/10/28/invalid-id.jsonl", invalidID, work,
		codexMeta(invalidID, work),
		codexMessage("user", "非 UUID 会话"))

	// A file without any identity is not a session at all.
	if err := os.WriteFile(filepath.Join(codexHome, "sessions", "2026", "10", "28", "noid.jsonl"),
		[]byte("{\"type\":\"response_item\",\"payload\":{}}\nnot json\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	catalog := newCatalogForTest([]sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
	})
	items, warnings := catalog.Refresh()

	// Every readable session is listed, sorted by native mtime. The non-UUID
	// identity and the identity-less file are not.
	ids := map[string]bool{}
	for _, item := range items {
		ids[item.ID] = true
	}
	for _, want := range []string{codexID, otherID, truncatedID, unknownID, oversizedID, claudeID} {
		if !ids[want] {
			t.Errorf("readable session %s disappeared from the list: %+v", want, items)
		}
	}
	if ids[invalidID] {
		t.Fatalf("non-UUID identity must not be listed: %+v", items)
	}
	if len(items) != 6 {
		t.Fatalf("want 6 readable sessions, got %d: %+v", len(items), items)
	}

	joined := strings.Join(warnings, "\n")
	for _, want := range []string{"不是 UUID", "损坏", "截断", "暂不支持"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q:\n%s", want, joined)
		}
	}

	// The machine-readable kinds travel alongside the human messages.
	kinds := map[string]bool{}
	for _, detail := range catalog.WarningDetails() {
		kinds[detail.Kind] = true
	}
	for _, want := range []string{"invalid_id", "corrupt", "truncated", "unsupported"} {
		if !kinds[want] {
			t.Errorf("missing warning kind %q in %+v", want, catalog.WarningDetails())
		}
	}
}

// TestScanWarningAggregationIsBounded proves a single noisy file cannot flood
// the refresh response with one line per record.
func TestScanWarningAggregationIsBounded(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	var b strings.Builder
	meta, err := json.Marshal(codexMeta(codexID, work))
	if err != nil {
		t.Fatal(err)
	}
	b.Write(meta)
	b.WriteByte('\n')
	for i := 0; i < 50; i++ {
		b.WriteString(`{"type":"future-` + string(rune('a'+i%26)) + `","payload":{}}` + "\n")
	}
	for i := 0; i < 50; i++ {
		b.WriteString("not json at all\n")
	}
	path := filepath.Join(home, "sessions", "2026", "10", "28", "noisy.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	catalog := newCatalogForTest([]sessions.Root{{Agent: "codex", Home: home}})
	items, warnings := catalog.Refresh()
	if len(items) != 1 || items[0].ID != codexID {
		t.Fatalf("noisy file must still produce its session: %+v", items)
	}
	if len(warnings) > 3 {
		t.Fatalf("warnings must be aggregated per kind, got %d: %v", len(warnings), warnings)
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "共 50 条") {
		t.Fatalf("aggregated warnings must carry the count:\n%s", joined)
	}
	if !strings.Contains(joined, "等") || !strings.Contains(joined, "种") {
		t.Fatalf("distinct unsupported types must be summarised:\n%s", joined)
	}
}
