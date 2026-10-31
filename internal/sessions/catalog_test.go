package sessions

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
)

const (
	codexID = "11111111-1111-4111-8111-111111111111"
	otherID = "22222222-2222-4222-8222-222222222222"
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
	catalog := New([]Root{{Agent: "codex", Home: home}})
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

	got, ok := catalog.Get(Key("codex", codexID))
	if !ok {
		t.Fatal("session not addressable by stable key")
	}
	want := Session{
		Key:      Key("codex", codexID),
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

	catalog := New([]Root{{Agent: "codex", Home: home}})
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

	catalog := New([]Root{{Agent: "codex", Home: home}})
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

	catalog := New([]Root{{Agent: "codex", Home: linkHome}})
	items, warnings := catalog.Refresh()
	if len(items) != 0 {
		t.Fatalf("linked root must not be followed, got %+v", items)
	}
	if len(warnings) == 0 {
		t.Fatal("expected a warning for the linked root")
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
	catalog := New([]Root{{Agent: "codex", Home: home}})
	if _, warnings := catalog.Refresh(); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	got, ok := catalog.Get(Key("codex", codexID))
	if !ok || got.Title != "原生标题" {
		t.Fatalf("native index title ignored: %+v", got)
	}
}

func TestRefreshKeepsResultsAndPicksUpChanges(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	writeCodexSession(t, home, "sessions/2026/10/28/one.jsonl", codexID, work,
		codexMeta(codexID, work), codexMessage("user", "第一个会话"))
	catalog := New([]Root{{Agent: "codex", Home: home}})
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
