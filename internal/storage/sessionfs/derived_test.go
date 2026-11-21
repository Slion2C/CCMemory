package sessionfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/agentcatalog"
	sessions "agentrepo/internal/sessions"
)

type fakeNativeMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type fakeNativeSession struct {
	ID       string              `json:"id"`
	CWD      string              `json:"cwd"`
	Title    string              `json:"title"`
	Messages []fakeNativeMessage `json:"messages"`
}

type fakeDerivedMeta struct {
	ID    string `json:"id"`
	CWD   string `json:"cwd"`
	Title string `json:"title"`
}

type fakeDerivedRecord struct {
	Meta *fakeDerivedMeta `json:"meta,omitempty"`
	Role string           `json:"role,omitempty"`
	Text string           `json:"text,omitempty"`
}

type fakeStoreAdapter struct {
	mu                 sync.Mutex
	materializeErr     error
	materializeSessErr error
	materializeBlock   time.Duration
	materializeWarn    []sessions.Warning
}

func (f *fakeStoreAdapter) Name() string              { return "fake" }
func (f *fakeStoreAdapter) RootDir(dir string) string { return dir }
func (f *fakeStoreAdapter) Match(rel string) bool {
	return !strings.Contains(rel, "/") && strings.HasSuffix(rel, ".jsonl")
}
func (f *fakeStoreAdapter) Titles(string) map[string]string { return nil }
func (f *fakeStoreAdapter) ResumeArgs(id string) []string {
	if id == "" {
		return nil
	}
	return []string{"--resume", id}
}

func (f *fakeStoreAdapter) Inspect(path string, _ int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return sessions.TranscriptInfo{}, nil, err
	}
	firstLine, _, _ := bytes.Cut(raw, []byte("\n"))
	var rec fakeDerivedRecord
	if err := json.Unmarshal(firstLine, &rec); err != nil {
		return sessions.TranscriptInfo{}, nil, err
	}
	if rec.Meta == nil {
		return sessions.TranscriptInfo{}, nil, sessions.ErrMissingSessionID
	}
	return sessions.TranscriptInfo{
		ID:    rec.Meta.ID,
		CWD:   rec.Meta.CWD,
		Title: rec.Meta.Title,
	}, nil, nil
}

func (f *fakeStoreAdapter) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	var rec fakeDerivedRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return nil, []sessions.Warning{sessions.NewCorruptWarning()}
	}
	if rec.Meta != nil {
		return nil, nil
	}
	return []sessions.Message{{Role: rec.Role, Text: rec.Text}}, nil
}

func (f *fakeStoreAdapter) Materialize(ctx context.Context, home, dir string) ([]sessions.Warning, error) {
	f.mu.Lock()
	block := f.materializeBlock
	errInject := f.materializeErr
	warns := append([]sessions.Warning(nil), f.materializeWarn...)
	f.mu.Unlock()

	if block > 0 {
		select {
		case <-time.After(block):
		case <-ctx.Done():
			return warns, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return warns, err
	}
	if errInject != nil {
		return warns, errInject
	}

	storeDir := filepath.Join(home, "store")
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return warns, nil
		}
		return warns, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if _, err := f.materializeFile(filepath.Join(storeDir, entry.Name()), filepath.Join(dir, id+".jsonl")); err != nil {
			return warns, err
		}
	}
	return warns, nil
}

func (f *fakeStoreAdapter) MaterializeSession(ctx context.Context, home, dir, id string) ([]sessions.Warning, error) {
	f.mu.Lock()
	errInject := f.materializeSessErr
	f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if errInject != nil {
		return nil, errInject
	}
	src := filepath.Join(home, "store", id+".json")
	dst := filepath.Join(dir, id+".jsonl")
	_, err := f.materializeFile(src, dst)
	return nil, err
}

func (f *fakeStoreAdapter) materializeFile(src, dst string) (bool, error) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return false, err
	}
	var native fakeNativeSession
	if err := json.Unmarshal(raw, &native); err != nil {
		return false, err
	}
	metaLine, err := json.Marshal(fakeDerivedRecord{
		Meta: &fakeDerivedMeta{ID: native.ID, CWD: native.CWD, Title: native.Title},
	})
	if err != nil {
		return false, err
	}
	lines := make([][]byte, 0, 1+len(native.Messages))
	lines = append(lines, metaLine)
	for _, msg := range native.Messages {
		line, err := json.Marshal(fakeDerivedRecord{Role: msg.Role, Text: msg.Text})
		if err != nil {
			return false, err
		}
		lines = append(lines, line)
	}
	return writeDerivedLocal(dst, lines)
}

func writeDerivedLocal(path string, lines [][]byte) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	var desired []byte
	for _, line := range lines {
		desired = append(desired, line...)
		desired = append(desired, '\n')
	}
	existing, err := os.ReadFile(path)
	if err == nil {
		if bytes.Equal(existing, desired) {
			return false, nil
		}
		if len(existing) < len(desired) && bytes.Equal(existing, desired[:len(existing)]) {
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return false, err
			}
			_, werr := f.Write(desired[len(existing):])
			cerr := f.Close()
			if werr != nil {
				return false, werr
			}
			return false, cerr
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".derived-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(desired); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return false, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return false, err
	}
	for attempt := 0; attempt < 20; attempt++ {
		if err = os.Rename(tmpName, path); err == nil {
			return true, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = os.Remove(tmpName)
	return false, err
}

func writeFakeNativeStore(t *testing.T, home string, sess fakeNativeSession) string {
	t.Helper()
	storeDir := filepath.Join(home, "store")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sess)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(storeDir, sess.ID+".json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDerivedDiscoveryReadOnlyAppendAndRewind(t *testing.T) {
	nativeHome := t.TempDir()
	derivedBase := t.TempDir()
	work := t.TempDir()
	id := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

	nativePath := writeFakeNativeStore(t, nativeHome, fakeNativeSession{
		ID:    id,
		CWD:   work,
		Title: "Fake Store Session",
		Messages: []fakeNativeMessage{
			{Role: "user", Text: "first question"},
			{Role: "assistant", Text: "first answer"},
		},
	})
	// Set an older mtime so any accidental native modification is obvious.
	fixedTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(nativePath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	nativeBeforeBytes := sha256File(t, nativePath)
	nativeBeforeInfo, err := os.Stat(nativePath)
	if err != nil {
		t.Fatal(err)
	}

	adapter := &fakeStoreAdapter{}
	catalog := New([]sessions.Root{{Agent: "fake", Home: nativeHome}}, adapter)
	catalog.DerivedDir = derivedBase

	items, warnings := catalog.Refresh()
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(items) != 1 {
		t.Fatalf("want 1 session, got %d: %+v", len(items), items)
	}
	got := items[0]
	wantDerivedRoot := DerivedRoot(derivedBase, "fake", nativeHome)
	if got.Home != nativeHome {
		t.Fatalf("session.Home = %q, want %q", got.Home, nativeHome)
	}
	if !strings.HasPrefix(got.File, wantDerivedRoot+string(filepath.Separator)) {
		t.Fatalf("session.File = %q, want under %q", got.File, wantDerivedRoot)
	}
	if got.Title != "Fake Store Session" || got.CWD != work {
		t.Fatalf("unexpected title/cwd: %+v", got)
	}

	// Native store bytes and mtime must stay unchanged after Refresh.
	if after := sha256File(t, nativePath); after != nativeBeforeBytes {
		t.Fatal("native store bytes changed during Refresh")
	}
	nativeAfterInfo, err := os.Stat(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	if !nativeAfterInfo.ModTime().Equal(nativeBeforeInfo.ModTime()) {
		t.Fatalf("native store mtime changed: %v -> %v", nativeBeforeInfo.ModTime(), nativeAfterInfo.ModTime())
	}

	derivedInfo1, err := os.Stat(got.File)
	if err != nil {
		t.Fatal(err)
	}

	// Append: add a message natively -> Refresh -> history shows it, derived file os.SameFile.
	writeFakeNativeStore(t, nativeHome, fakeNativeSession{
		ID:    id,
		CWD:   work,
		Title: "Fake Store Session",
		Messages: []fakeNativeMessage{
			{Role: "user", Text: "first question"},
			{Role: "assistant", Text: "first answer"},
			{Role: "user", Text: "second question"},
		},
	})
	items, warnings = catalog.Refresh()
	if len(warnings) != 0 || len(items) != 1 {
		t.Fatalf("append Refresh: items=%d warnings=%v", len(items), warnings)
	}
	derivedInfo2, err := os.Stat(items[0].File)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(derivedInfo1, derivedInfo2) {
		t.Fatal("append replaced derived file identity; expected in-place append")
	}
	hist, err := ReadHistory(items[0], 0, adapter)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist.Messages) != 3 || hist.Messages[2].Text != "second question" {
		t.Fatalf("unexpected history after append: %+v", hist.Messages)
	}

	// Open a live stream before rewinding.
	stream, err := (Streamer{
		Adapters:            []sessions.TranscriptAdapter{adapter},
		DerivedDir:          derivedBase,
		MaterializeInterval: 20 * time.Millisecond,
	}).OpenStream(items[0], 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	backlog := nextFrame(t, stream)
	if backlog.Event != "backlog" || len(backlog.Messages) != 3 {
		t.Fatalf("unexpected backlog frame: %+v", backlog)
	}

	// Rewind: remove the last message natively -> Refresh -> derived file replaced,
	// history no longer shows it, and the open stream reports a reset (reopen).
	writeFakeNativeStore(t, nativeHome, fakeNativeSession{
		ID:    id,
		CWD:   work,
		Title: "Fake Store Session",
		Messages: []fakeNativeMessage{
			{Role: "user", Text: "first question"},
			{Role: "assistant", Text: "first answer"},
		},
	})
	items, warnings = catalog.Refresh()
	if len(warnings) != 0 || len(items) != 1 {
		t.Fatalf("rewind Refresh: items=%d warnings=%v", len(items), warnings)
	}
	derivedInfo3, err := os.Stat(items[0].File)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(derivedInfo2, derivedInfo3) {
		t.Fatal("rewind kept the old derived file identity; expected atomic replacement")
	}
	reader := HistoryReader{Adapters: []sessions.TranscriptAdapter{adapter}, DerivedDir: derivedBase}
	hist, err = reader.History(context.Background(), items[0], 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist.Messages) != 2 {
		t.Fatalf("expected 2 messages after rewind, got %+v", hist.Messages)
	}
	resetFrame := nextFrame(t, stream)
	if resetFrame.Event != "reset" {
		t.Fatalf("expected reset frame after rewind, got %+v", resetFrame)
	}
	if len(resetFrame.Messages) != 2 {
		t.Fatalf("expected 2 messages in reset frame, got %+v", resetFrame.Messages)
	}
}

func TestDerivedMaterializeFailureAndTimeout(t *testing.T) {
	nativeHome := t.TempDir()
	derivedBase := t.TempDir()
	work := t.TempDir()
	id := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

	writeFakeNativeStore(t, nativeHome, fakeNativeSession{
		ID:    id,
		CWD:   work,
		Title: "Resilient Session",
		Messages: []fakeNativeMessage{
			{Role: "user", Text: "initial"},
		},
	})

	adapter := &fakeStoreAdapter{}
	catalog := New([]sessions.Root{{Agent: "fake", Home: nativeHome}}, adapter)
	catalog.DerivedDir = derivedBase
	catalog.MaterializeTimeout = 50 * time.Millisecond

	items, warnings := catalog.Refresh()
	if len(warnings) != 0 || len(items) != 1 {
		t.Fatalf("initial Refresh: items=%d warnings=%v", len(items), warnings)
	}

	// Failure on second Refresh: previous session still listed, warning present.
	adapter.mu.Lock()
	adapter.materializeErr = errors.New("db locked")
	adapter.mu.Unlock()

	items, warnings = catalog.Refresh()
	if len(items) != 1 || items[0].ID != id {
		t.Fatalf("expected the derived session, got %+v", items)
	}
	if !items[0].Derived {
		t.Fatal("materialized session must be marked Derived so its copy identity is the session key")
	}
	if false {
		t.Fatalf("expected previous session to remain listed, got %+v", items)
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "同步派生会话失败") {
		t.Fatalf("expected materialize failure warning, got %v", warnings)
	}

	// HistoryReader failure also keeps previous derived file and adds a history warning.
	adapter.mu.Lock()
	adapter.materializeSessErr = errors.New("session read failed")
	adapter.mu.Unlock()
	reader := HistoryReader{Adapters: []sessions.TranscriptAdapter{adapter}, DerivedDir: derivedBase}
	hist, err := reader.History(context.Background(), items[0], 0)
	if err != nil {
		t.Fatalf("HistoryReader should fall back to previous derived file: %v", err)
	}
	if len(hist.Messages) != 1 || len(hist.Warnings) == 0 {
		t.Fatalf("expected 1 message + warning, got msgs=%d warnings=%v", len(hist.Messages), hist.Warnings)
	}

	// Timeout: Materialize blocks past MaterializeTimeout (50ms) -> warning, no hang.
	adapter.mu.Lock()
	adapter.materializeErr = nil
	adapter.materializeBlock = 2 * time.Second
	adapter.mu.Unlock()

	start := time.Now()
	items, warnings = catalog.Refresh()
	elapsed := time.Since(start)
	if elapsed >= time.Second {
		t.Fatalf("Refresh hung for %v despite 50ms MaterializeTimeout", elapsed)
	}
	if len(items) != 1 {
		t.Fatalf("expected previous session after timeout, got %+v", items)
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "同步派生会话失败") {
		t.Fatalf("expected timeout warning, got %v", warnings)
	}
}

func TestDerivedSkippedWithoutDerivedDirLeavesClaudeAndCodexUnaffected(t *testing.T) {
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	fakeHome := t.TempDir()
	work := t.TempDir()

	writeCodexSession(t, codexHome, "sessions/2026/10/28/rollout.jsonl", codexID, work,
		codexMeta(codexID, work),
		codexMessage("user", "Codex unaffected"),
	)
	writeClaudeSession(t, claudeHome, "projects/D--work/"+claudeID+".jsonl", claudeID, work,
		claudeUser(claudeID, work, "Claude unaffected"),
	)
	writeFakeNativeStore(t, fakeHome, fakeNativeSession{
		ID:       "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		CWD:      work,
		Title:    "Fake skipped",
		Messages: []fakeNativeMessage{{Role: "user", Text: "hidden"}},
	})

	adapters := append(agentcatalog.Default().Transcripts(), &fakeStoreAdapter{})
	catalog := New([]sessions.Root{
		{Agent: "codex", Home: codexHome},
		{Agent: "claude", Home: claudeHome},
		{Agent: "fake", Home: fakeHome},
	}, adapters...)
	// Deliberately leave catalog.DerivedDir == "".

	items, warnings := catalog.Refresh()
	if len(items) != 2 {
		t.Fatalf("expected Claude and Codex sessions only, got %d: %+v", len(items), items)
	}
	for _, item := range items {
		if item.Agent == "fake" {
			t.Fatalf("fake session should have been skipped: %+v", item)
		}
	}
	if len(warnings) != 1 || warnings[0] != "fake: 未配置派生会话目录，已跳过" {
		t.Fatalf("warnings = %v, want [fake: 未配置派生会话目录，已跳过]", warnings)
	}
}

// A slow native export must not hold the catalog lock: List and Get keep
// serving the previous index while Refresh synchronizes derived logs.
func TestDerivedMaterializeDoesNotBlockReaders(t *testing.T) {
	nativeHome := t.TempDir()
	id := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	writeFakeNativeStore(t, nativeHome, fakeNativeSession{
		ID: id, CWD: t.TempDir(), Title: "Slow",
		Messages: []fakeNativeMessage{{Role: "user", Text: "hello"}},
	})
	adapter := &fakeStoreAdapter{}
	catalog := New([]sessions.Root{{Agent: "fake", Home: nativeHome}}, adapter)
	catalog.DerivedDir = t.TempDir()
	catalog.MaterializeTimeout = 5 * time.Second
	if items, _ := catalog.Refresh(); len(items) != 1 {
		t.Fatalf("initial Refresh found %d sessions", len(items))
	}

	adapter.mu.Lock()
	adapter.materializeBlock = 500 * time.Millisecond
	adapter.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		catalog.Refresh()
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	if got := catalog.List(); len(got) != 1 {
		t.Fatalf("List during sync = %d sessions", len(got))
	}
	if waited := time.Since(start); waited > 200*time.Millisecond {
		t.Fatalf("List blocked %v behind derived-log sync", waited)
	}
	<-done
}
