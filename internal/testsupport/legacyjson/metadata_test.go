package legacyjson

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"agentrepo/internal/sessions"
)

// nativeSession is a catalog row before management attributes are applied.
func nativeSession(key string) sessions.Session {
	return sessions.Session{Key: key, ID: "11111111-1111-4111-8111-111111111111", Agent: "codex", Title: "原生标题"}
}

func TestMetadataPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	m, err := OpenMetadata(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p := m.Problem(); p != nil {
		t.Fatalf("fresh store must be healthy: %v", p)
	}

	if err := m.Set("abc", sessions.Annotation{Title: "我的会话", Favorite: true, Hidden: true}); err != nil {
		t.Fatal(err)
	}
	got := m.Apply(nativeSession("abc"))
	if got.Title != "我的会话" || !got.Favorite || !got.Hidden {
		t.Fatalf("attributes not applied: %+v", got)
	}

	reopened, err := OpenMetadata(dir)
	if err != nil {
		t.Fatal(err)
	}
	got = reopened.Apply(nativeSession("abc"))
	if got.Title != "我的会话" || !got.Favorite || !got.Hidden {
		t.Fatalf("attributes lost across reopen: %+v", got)
	}

	// The file is a readable map keyed by session key.
	raw, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]sessions.Annotation
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("metadata file is not valid JSON: %v\n%s", err, raw)
	}
	if entry, ok := stored["abc"]; !ok || entry.Title != "我的会话" || !entry.Favorite || !entry.Hidden {
		t.Fatalf("unexpected metadata file shape: %s", raw)
	}
}

func TestMetadataEmptyAnnotationClearsOverride(t *testing.T) {
	m, err := OpenMetadata(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Set("abc", sessions.Annotation{Title: "临时名称", Favorite: true}); err != nil {
		t.Fatal(err)
	}
	if err := m.Set("abc", sessions.Annotation{}); err != nil {
		t.Fatal(err)
	}
	got := m.Apply(nativeSession("abc"))
	if got.Title != "原生标题" || got.Favorite || got.Hidden {
		t.Fatalf("empty annotation must clear the override: %+v", got)
	}
}

func TestMetadataAtomicReplace(t *testing.T) {
	dir := t.TempDir()
	m, err := OpenMetadata(dir)
	if err != nil {
		t.Fatal(err)
	}

	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			key := strings.Repeat("k", n+1)
			if err := m.Set(key, sessions.Annotation{Title: "名称", Favorite: n%2 == 0}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent set failed: %v", err)
	}

	// Every write is a complete atomic replacement: the file always parses and
	// no temporary file is left behind.
	raw, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]sessions.Annotation
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("metadata file corrupted by concurrent writes: %v\n%s", err, raw)
	}
	if len(stored) != writers {
		t.Fatalf("lost concurrent updates: got %d entries, want %d", len(stored), writers)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, "metadata-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

func TestMetadataCorruptFileIsRefusedNotReset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "metadata.json")
	corrupt := []byte(`{"not": "closed"`)
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	m, err := OpenMetadata(dir)
	if err != nil {
		t.Fatalf("a corrupt file must not prevent startup: %v", err)
	}
	if m.Problem() == nil {
		t.Fatal("corrupt file must be reported as a problem")
	}
	if !strings.Contains(m.Problem().Error(), "损坏") {
		t.Fatalf("problem message must be readable Chinese: %v", m.Problem())
	}

	// Writes are refused instead of silently replacing the damaged file.
	if err := m.Set("abc", sessions.Annotation{Title: "写入"}); !errors.Is(err, sessions.ErrMetadataCorrupt) {
		t.Fatalf("Set error = %v, want sessions.ErrMetadataCorrupt", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(corrupt) {
		t.Fatalf("corrupt metadata was overwritten:\n got %q\nwant %q", after, corrupt)
	}
}

func TestMetadataRecoversAfterUserFixesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "metadata.json")
	if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := OpenMetadata(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Set("abc", sessions.Annotation{Title: "写入"}); !errors.Is(err, sessions.ErrMetadataCorrupt) {
		t.Fatalf("Set error = %v, want sessions.ErrMetadataCorrupt", err)
	}

	// The user repairs the file while the server is running; existing entries
	// must be kept and writes must resume without a restart.
	fixed := []byte(`{"other": {"title": "已有属性", "favorite": true}}`)
	if err := os.WriteFile(path, fixed, 0o600); err != nil {
		t.Fatal(err)
	}
	if p := m.Problem(); p != nil {
		t.Fatalf("problem should clear after the file is repaired: %v", p)
	}
	if got := m.Apply(nativeSession("other")); got.Title != "已有属性" || !got.Favorite {
		t.Fatalf("repaired entries not adopted: %+v", got)
	}
	if err := m.Set("abc", sessions.Annotation{Title: "写入"}); err != nil {
		t.Fatalf("writes must resume after repair: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]sessions.Annotation
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("repaired file was corrupted again: %v\n%s", err, raw)
	}
	if stored["other"].Title != "已有属性" || stored["abc"].Title != "写入" {
		t.Fatalf("entries lost after repair: %s", raw)
	}
}
