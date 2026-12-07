package runnerengine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/sessions"
)

// fakeDerivedAdapter implements the materializer seam without touching a native
// store. Only MaterializeSession is called by live refresh.
type fakeDerivedAdapter struct {
	sessions.TranscriptAdapter
	calls int
	body  []byte
}

func (f *fakeDerivedAdapter) Materialize(context.Context, string, string) ([]sessions.Warning, error) {
	return nil, nil
}

func (f *fakeDerivedAdapter) MaterializeSession(_ context.Context, _ string, dir, id string) ([]sessions.Warning, error) {
	f.calls++
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return nil, os.WriteFile(filepath.Join(dir, id+".jsonl"), f.body, 0o600)
}

func TestLiveSyncRefreshesDerivedTranscript(t *testing.T) {
	base := t.TempDir()
	adapter := &fakeDerivedAdapter{body: []byte("{\"kind\":\"meta\"}\n{\"kind\":\"record\",\"n\":1}\n")}
	live := &LiveSync{
		dir:        filepath.Join(base, "live"),
		derivedDir: filepath.Join(base, "derived"),
		adapters:   map[string]sessions.TranscriptAdapter{"agy": adapter},
		track:      map[string]*sourceTrack{},
	}
	item := sessions.Session{
		Agent:   "agy",
		ID:      "session-1",
		Home:    filepath.Join(base, "home"),
		Derived: true,
	}
	tr := live.trackOf("lineage-1")
	now := time.Unix(1_000, 0)

	live.refreshDerived(context.Background(), now, item, tr)
	if adapter.calls != 1 {
		t.Fatalf("materialize calls = %d, want 1", adapter.calls)
	}
	path := filepath.Join(live.derivedRoot(item.Agent, item.Home), item.ID+".jsonl")
	if got, err := os.ReadFile(path); err != nil || string(got) != string(adapter.body) {
		t.Fatalf("derived file = %q, err=%v", got, err)
	}

	// The interval keeps a busy tick from re-reading the native store every pass.
	live.refreshDerived(context.Background(), now.Add(time.Second), item, tr)
	if adapter.calls != 1 {
		t.Fatalf("materialize calls inside interval = %d, want 1", adapter.calls)
	}

	// A later pass sees the new native records and rewrites the derived file.
	adapter.body = append(adapter.body, []byte("{\"kind\":\"record\",\"n\":2}\n")...)
	live.refreshDerived(context.Background(), now.Add(3*time.Second), item, tr)
	if adapter.calls != 2 {
		t.Fatalf("materialize calls after interval = %d, want 2", adapter.calls)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(adapter.body) {
		t.Fatalf("refreshed derived file = %q, err=%v", got, err)
	}

	// Non-derived sessions read their native file directly.
	plain := item
	plain.Derived = false
	live.refreshDerived(context.Background(), now.Add(6*time.Second), plain, tr)
	if adapter.calls != 2 {
		t.Fatalf("materialize calls for non-derived session = %d, want 2", adapter.calls)
	}
}
