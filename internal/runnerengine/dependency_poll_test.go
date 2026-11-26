package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func dependencyPath(t *testing.T, f persistFixture, name string) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(f.file), f.item.ID, "tool-results", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeDependency(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Only a companion changes after the main transcript has been fully synchronized.
// The periodic metadata hint must wake an idle delta without requiring a new turn.
func TestDependencyOnlyPollSchedulesAddModifyAndDelete(t *testing.T) {
	for _, change := range []string{"add", "modify", "delete"} {
		t.Run(change, func(t *testing.T) {
			f := newPersistFixture(t, 3)
			path := dependencyPath(t, f, "tool.txt")
			if change != "add" {
				writeDependency(t, path, "original tool result")
			}
			f.cfg.LiveBootstrap = true
			live := f.liveFor(t)
			store := newRecordingStore()
			live.store = store
			ctx := context.Background()
			now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
			captureBaselineFor(t, ctx, live, f, now)
			// Projection keeps its change marker for one bounded catch-up check.
			if err := live.syncLease(ctx, now.Add(2*time.Minute+5*time.Second), "tok", f.hub.snapshot(), f.hub.state); err != nil {
				t.Fatal(err)
			}
			live.bootstrap = false // deletion needs explicit new material, never an implicit capture
			tr := live.trackOf(f.hub.state.ID)
			if !tr.delta.changed.IsZero() || !tr.proj.changed.IsZero() {
				t.Fatalf("fixture must settle both streams before the companion changes: %+v", tr)
			}
			native, err := os.Stat(f.file)
			if err != nil {
				t.Fatal(err)
			}
			beforeReads := live.transcriptReads.Load()
			beforeBatches := len(f.hub.batchIDs)
			beforePublishes := len(f.hub.livePublishes)
			switch change {
			case "add":
				writeDependency(t, path, "new tool result")
			case "modify":
				writeDependency(t, path, "updated tool result with another length")
			case "delete":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			pass := func(at time.Time) error {
				return live.syncLease(ctx, at, "tok", f.hub.snapshot(), f.hub.state)
			}
			pollAt := now.Add(3 * time.Minute)
			if err := pass(pollAt); err != nil {
				t.Fatalf("metadata poll: %v", err)
			}
			if tr.delta.changed.IsZero() || !tr.proj.changed.IsZero() {
				t.Fatal("companion change must dirty delta only")
			}
			err = pass(pollAt.Add(2 * time.Minute))
			if change == "delete" {
				if !errors.Is(err, ErrNeedBaseline) {
					t.Fatalf("a missing dependency must need a new explicit baseline: %v", err)
				}
				if got := mustLedger(t, live, f); len(got.Baseline.Dependencies) != 1 {
					t.Fatal("a metadata deletion hint must not silently retire a dependency")
				}
			} else {
				if err != nil {
					t.Fatalf("dependency-only send: %v", err)
				}
				if len(f.hub.livePublishes) <= beforePublishes {
					t.Fatal("companion change never produced a live publish")
				}
				q := f.hub.livePublishes[len(f.hub.livePublishes)-1]
				if q.Live.Kind != lineage.KindDelta {
					t.Fatalf("companion change published %s, not delta", q.Live.Kind)
				}
				var manifest livesync.DeltaManifest
				if err := json.Unmarshal(q.Live.Manifest, &manifest); err != nil || manifest.FromOffset != native.Size() || manifest.ToOffset != native.Size() {
					t.Fatalf("companion update must be a From == To delta: %+v (%v)", manifest, err)
				}
				ledger := mustLedger(t, live, f)
				if ledger.Offset != native.Size() || len(ledger.Baseline.Dependencies) != 1 {
					t.Fatalf("dependency-only commit moved the wrong state: %+v", ledger)
				}
				for _, obj := range store.objects {
					if obj.kind == livesync.DeltaKind && !strings.Contains(string(obj.data), `"dependencyUpdates"`) {
						t.Fatalf("dependency-only manifest lacks updates: %s", obj.data)
					}
				}
			}
			if live.transcriptReads.Load() != beforeReads || len(f.hub.batchIDs) != beforeBatches {
				t.Fatal("dependency metadata polling re-read or re-uploaded canonical transcript bodies")
			}
			after, err := os.Stat(f.file)
			if err != nil || after.Size() != native.Size() || !after.ModTime().Equal(native.ModTime()) {
				t.Fatal("the main transcript must remain unchanged throughout the test")
			}
		})
	}
}

// An invalid meta body proves the hint does not call Collect or read JSON. The
// strict sender may reject this companion later; polling only observes metadata.
func TestDependencyPollIsMetadataOnlyAndLowFrequency(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	path := filepath.Join(filepath.Dir(f.file), f.item.ID, "invalid.meta.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	writeDependency(t, path, "not JSON")
	tr := &sourceTrack{}
	ctx := context.Background()
	now := time.Date(2026, 11, 5, 11, 0, 0, 0, time.UTC)
	if err := live.pollDependencies(ctx, now, f.item, f.hub.state.ID, tr); err != nil {
		t.Fatal(err)
	}
	if !tr.delta.changed.IsZero() {
		t.Fatal("initial inventory must not add another dirty signal")
	}
	writeDependency(t, path, "still not JSON, changed size")
	if err := live.pollDependencies(ctx, now.Add(time.Second), f.item, f.hub.state.ID, tr); err != nil {
		t.Fatal(err)
	}
	if !tr.delta.changed.IsZero() {
		t.Fatal("poll ignored its cadence")
	}
	if err := live.pollDependencies(ctx, now.Add(dependencyPollInterval), f.item, f.hub.state.ID, tr); err != nil {
		t.Fatal(err)
	}
	if tr.delta.changed.IsZero() || !tr.proj.changed.IsZero() {
		t.Fatal("due metadata change must wake delta only")
	}
}

// Codex has no companion directory. Poll only its declared dependency paths;
// changes to other rollouts in the same date directory must not wake this source.
func TestDependencyPollCodexKnownDependencyOnly(t *testing.T) {
	home := t.TempDir()
	id := "11111111-1111-4111-8111-111111111111"
	main := filepath.Join(home, "sessions", "2026", "11", "05", "rollout-2026-11-05T10-00-00-"+id+".jsonl")
	dep := filepath.Join(home, "archived_sessions", "base.jsonl")
	for _, path := range []string{main, dep} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		writeDependency(t, path, "metadata poll does not parse native bodies")
	}
	item := sessions.Session{Agent: codex.CodexAgent, ID: id, Home: home, File: main}
	live := &LiveSync{dir: t.TempDir(), engine: agentstate.New(codex.State{})}
	if err := (livesync.LedgerStore{Dir: live.dir}).Save("codex-poll", livesync.Ledger{Baseline: livesync.Baseline{
		Dependencies: []livesync.DependencyRef{{Logical: "archived_sessions/base.jsonl"}},
	}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	tr := &sourceTrack{}
	if err := live.pollDependencies(ctx, now, item, "codex-poll", tr); err != nil {
		t.Fatal(err)
	}
	writeDependency(t, filepath.Join(filepath.Dir(main), "unrelated.jsonl"), "other session")
	if err := live.pollDependencies(ctx, now.Add(dependencyPollInterval), item, "codex-poll", tr); err != nil {
		t.Fatal(err)
	}
	if !tr.delta.changed.IsZero() {
		t.Fatal("unrelated Codex rollout woke this lineage")
	}
	writeDependency(t, dep, "changed declared dependency")
	if err := live.pollDependencies(ctx, now.Add(2*dependencyPollInterval), item, "codex-poll", tr); err != nil {
		t.Fatal(err)
	}
	if tr.delta.changed.IsZero() || !tr.proj.changed.IsZero() {
		t.Fatal("known Codex dependency did not wake delta only")
	}
}

func TestDependencyPollBoundAndCancellation(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	path := filepath.Join(filepath.Dir(f.file), f.item.ID)
	for i := 0; i <= dependencyPollDepth+1; i++ {
		path = filepath.Join(path, "d")
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	tr := &sourceTrack{}
	ctx := context.Background()
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	if err := live.pollDependencies(ctx, now, f.item, f.hub.state.ID, tr); !errors.Is(err, errDependencyPollLimit) {
		t.Fatalf("deep metadata tree must stop at a bound: %v", err)
	}
	if tr.delta.changed.IsZero() {
		t.Fatal("bounded hint must wake strict sender, not disable it")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	clean := &sourceTrack{}
	if err := live.pollDependencies(cancelled, now, f.item, f.hub.state.ID, clean); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled poll = %v", err)
	}
	if !clean.delta.changed.IsZero() {
		t.Fatal("cancelled metadata hint must not dirty a stopped worker")
	}
}
