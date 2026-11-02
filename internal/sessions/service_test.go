package sessions_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	. "agentrepo/internal/sessions"
	"agentrepo/internal/testsupport"
)

const nativeID = "11111111-1111-4111-8111-111111111111"

func TestLegacyMetadataImportKeepsFileAndBytes(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	native := writeCodex(t, home, cwd)
	key := Key("codex", nativeID)
	meta := filepath.Join(dataDir, "metadata.json")
	body := []byte("{\n  \"" + key + "\": {\"title\": \"导入的名称\", \"favorite\": true, \"hidden\": false}\n}\n")
	if err := os.WriteFile(meta, body, 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, meta)
	nativeBefore := snapshot(t, native)

	svc := openLocal(t, dataDir, home)
	if problem := svc.Problem(); problem != nil {
		t.Fatal(problem)
	}
	items, metaErr, err := svc.List()
	if err != nil {
		t.Fatal(err)
	}
	if metaErr != "" {
		t.Fatalf("metadata warning = %q", metaErr)
	}
	if len(items) != 1 || items[0].Title != "导入的名称" || !items[0].Favorite {
		t.Fatalf("imported list = %+v", items)
	}
	before.unchanged(t, meta)
	nativeBefore.unchanged(t, native)

	// A later edit of the JSON file must not clobber SQLite, and must not be rewritten.
	if err := svc.SetAnnotation(key, Annotation{Title: "库里的名称", Favorite: true}); err != nil {
		t.Fatal(err)
	}
	rewritten := []byte("{\n  \"" + key + "\": {\"title\": \"文件被改过\", \"favorite\": false, \"hidden\": true}\n}\n")
	if err := os.WriteFile(meta, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	edited := snapshot(t, meta)
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}

	again := openLocal(t, dataDir, home)
	defer again.Close()
	items, _, err = again.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title != "库里的名称" || !items[0].Favorite || items[0].Hidden {
		t.Fatalf("sqlite must stay authoritative after import: %+v", items)
	}
	edited.unchanged(t, meta)
	nativeBefore.unchanged(t, native)
}

func TestCorruptLegacyMetadataIsNotReset(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	native := writeCodex(t, home, cwd)
	nativeBefore := snapshot(t, native)
	meta := filepath.Join(dataDir, "metadata.json")
	corrupt := []byte(`{"broken": `)
	if err := os.WriteFile(meta, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, meta)

	svc := openLocal(t, dataDir, home)
	defer svc.Close()
	if problem := svc.Problem(); problem == nil || !strings.Contains(problem.Error(), "损坏") {
		t.Fatalf("problem = %v", problem)
	}
	items, metaErr, err := svc.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != nativeID {
		t.Fatalf("catalog must survive a corrupt attribute file: %+v", items)
	}
	if !strings.Contains(metaErr, "损坏") {
		t.Fatalf("UI warning = %q", metaErr)
	}
	if items[0].Favorite || items[0].Hidden || items[0].Title == "" {
		t.Fatalf("corrupt file invented attributes: %+v", items[0])
	}
	key := Key("codex", nativeID)
	err = svc.SetAnnotation(key, Annotation{Title: "不应写入"})
	if err == nil || !strings.Contains(err.Error(), "损坏") {
		t.Fatalf("write error = %v", err)
	}
	before.unchanged(t, meta)
	nativeBefore.unchanged(t, native)

	fixed := []byte(`{"` + key + `": {"title": "修复后的名称", "favorite": false, "hidden": true}}`)
	if err := os.WriteFile(meta, fixed, 0o600); err != nil {
		t.Fatal(err)
	}
	items, metaErr, err = svc.List()
	if err != nil {
		t.Fatal(err)
	}
	if metaErr != "" {
		t.Fatalf("banner must clear after repair: %q", metaErr)
	}
	if len(items) != 1 || items[0].Title != "修复后的名称" || !items[0].Hidden {
		t.Fatalf("repaired attributes = %+v", items)
	}
	if err := svc.SetAnnotation(key, Annotation{Title: "修复后的名称", Hidden: true, Favorite: true}); err != nil {
		t.Fatal(err)
	}
	nativeBefore.unchanged(t, native)
	fixedSnap := snapshot(t, meta)
	fixedSnap.unchanged(t, meta)
}

func TestRefreshListAndAnnotateDoNotTouchNativeFiles(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	native := writeCodex(t, home, cwd)
	before := snapshot(t, native)
	svc := openLocal(t, dataDir, home)
	defer svc.Close()

	if _, _, err := svc.Refresh(); err != nil {
		t.Fatal(err)
	}
	items, _, err := svc.List()
	if err != nil || len(items) != 1 {
		t.Fatalf("list = %+v, %v", items, err)
	}
	if err := svc.SetAnnotation(items[0].Key, Annotation{Title: "只改属性", Favorite: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.List(); err != nil {
		t.Fatal(err)
	}
	before.unchanged(t, native)
}

func TestHubReadsDirectoryPersistedByLocal(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	writeCodex(t, home, cwd)
	localSvc := openLocal(t, dataDir, home)
	key := Key("codex", nativeID)
	if err := localSvc.SetAnnotation(key, Annotation{Title: "跨模式", Favorite: true}); err != nil {
		t.Fatal(err)
	}
	if err := localSvc.Close(); err != nil {
		t.Fatal(err)
	}

	hubSvc, err := testsupport.OpenHub(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hubSvc.Close() })
	items, _, err := hubSvc.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title != "跨模式" || !items[0].Favorite || items[0].File == "" {
		t.Fatalf("hub directory = %+v", items)
	}
	if _, ok, err := hubSvc.Get(key); err != nil || !ok {
		t.Fatalf("hub get ok=%v err=%v", ok, err)
	}
}

func TestHubDerivesLegacyLocalRepositorySummary(t *testing.T) {
	dataDir := t.TempDir()
	home := t.TempDir()
	cwd := filepath.Join(t.TempDir(), "legacy-project")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCodex(t, home, cwd)
	localSvc, err := testsupport.OpenLocal(dataDir, []sessions.Root{{Agent: "codex", Home: home}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := localSvc.Refresh(); err != nil {
		t.Fatal(err)
	}
	if err := localSvc.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate a v2 database: sessions have no repository identity and the v3
	// workspace table has no historical rows to reconstruct it from.
	db, err := sql.Open("sqlite", filepath.ToSlash(testsupport.DatabasePath(dataDir)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE sessions SET repo_key = '', repo_name = '', local_only = 1; DELETE FROM device_workspaces;`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	svc, err := testsupport.OpenHub(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	items, _, err := svc.List()
	if err != nil || len(items) != 1 || items[0].RepoKey == "" || !items[0].LocalOnly {
		t.Fatalf("legacy session identity = %+v, %v", items, err)
	}
	if len(FilterSessions(items, []string{items[0].RepoKey})) != 1 {
		t.Fatal("restricted repository grant could not use derived local key")
	}
	repos, err := svc.RepositoriesFor(items)
	if err != nil || len(repos) != 1 {
		t.Fatalf("legacy repositories = %+v, %v", repos, err)
	}
	if !repos[0].LocalOnly || repos[0].RepoKey != items[0].RepoKey || repos[0].SessionCount != 1 || len(repos[0].Workspaces) != 1 || !repos[0].Workspaces[0].LocalOnly {
		t.Fatalf("legacy local summary = %+v", repos)
	}
}

func TestApplyAnnotationKeepsBlankTitle(t *testing.T) {
	native := Session{Key: "k", Title: "原生标题"}
	got := ApplyAnnotation(native, Annotation{Favorite: true})
	if got.Title != "原生标题" || !got.Favorite {
		t.Fatalf("apply = %+v", got)
	}
}

func openLocal(t *testing.T, dataDir, home string) *testsupport.Service {
	t.Helper()
	svc, err := testsupport.OpenLocal(dataDir, []Root{{Agent: "codex", Home: home}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if _, _, err := svc.Refresh(); err != nil {
		t.Fatal(err)
	}
	return svc
}

func writeCodex(t *testing.T, home, cwd string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "10", "28", "rollout-test.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []any{
		map[string]any{
			"timestamp": "2026-10-28T09:00:00Z",
			"type":      "session_meta",
			"payload":   map[string]any{"id": nativeID, "cwd": cwd},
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

type fileSnap struct {
	info os.FileInfo
	sum  [32]byte
}

func snapshot(t *testing.T, path string) fileSnap {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fileSnap{info: info, sum: sha256.Sum256(raw)}
}

func (s fileSnap) unchanged(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(s.info, info) {
		t.Fatalf("%s was replaced", path)
	}
	if !s.info.ModTime().Equal(info.ModTime()) || s.info.Size() != info.Size() {
		t.Fatalf("%s metadata changed: before %s/%d after %s/%d", path, s.info.ModTime(), s.info.Size(), info.ModTime(), info.Size())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(raw) != s.sum {
		t.Fatalf("%s bytes changed", path)
	}
	_ = time.Second
}
