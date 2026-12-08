package runnerengine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// countingSource counts how many directory snapshots a worker pass takes.
type countingSource struct {
	items []sessions.Session
	calls atomic.Int32
}

func (s *countingSource) Snapshot(context.Context, string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	s.calls.Add(1)
	return s.items, nil, nil
}

// lookupHub satisfies Hub for a pass that must not send anything.
type lookupHub struct{ snap lineage.Snapshot }

func (h lookupHub) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	return h.snap, nil
}

func (h lookupHub) ProtocolLivePublish(context.Context, string, lineage.Request) (lineage.LiveReceipt, error) {
	return lineage.LiveReceipt{}, errors.New("unexpected live publish in a source-lookup test")
}

// P1-13: one tick resolves every leased copy from a single source snapshot and a
// NativeKey index. Two leases used to take two snapshots (and two EvalSymlinks
// walks) per tick.
func TestTickSnapshotsSourceOncePerPass(t *testing.T) {
	itemA, homeA := newCaptureClaude(t)
	itemB, homeB := newCaptureClaude(t)
	// Both natives deliberately share a catalog key (same UUID); the home
	// identity is what separates them.
	if itemA.Key != itemB.Key {
		t.Fatalf("fixture keys differ: %q vs %q", itemA.Key, itemB.Key)
	}
	rt := lineage.Runtime{DeviceID: "dev-lookup", ID: "rt-lookup", Generation: 1}
	copies := []lineage.Copy{
		{ID: "copy-a", DeviceID: rt.DeviceID, NativeKey: itemA.Key, HomeID: homeA, LineageID: "lin-a"},
		{ID: "copy-b", DeviceID: rt.DeviceID, NativeKey: itemB.Key, HomeID: homeVariant(t, homeB), LineageID: "lin-b"},
	}
	states := []lineage.State{
		{ID: "lin-a", HistoryHead: lineage.EmptyHead(), Lease: &lineage.Lease{Claim: lineage.Claim{LeaseID: "L-a", Epoch: 1, Runtime: rt, CopyID: "copy-a"}, Mode: "observed", RunID: "run-a"}},
		{ID: "lin-b", HistoryHead: lineage.EmptyHead(), Lease: &lineage.Lease{Claim: lineage.Claim{LeaseID: "L-b", Epoch: 1, Runtime: rt, CopyID: "copy-b"}, Mode: "observed", RunID: "run-b"}},
	}
	snap := lineage.Snapshot{Runtime: rt, States: states, Copies: copies}

	cfg := Config{
		DataDir: t.TempDir(), State: agentstate.New(claude.State{}, codex.State{}),
		DeltaInterval: time.Hour, CanonicalInterval: time.Hour, DeltaBytesPerHour: 1 << 30,
		AutoListen: true,
	}
	source := &countingSource{items: []sessions.Session{itemA, itemB}}
	adapters := map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}}
	protocol := NewProtocolRunner(cfg, source, nil, nil, adapters)
	live := NewLiveSync(cfg, protocol, source, lookupHub{snap: snap}, adapters)
	t.Cleanup(func() { closeTestPreparations(t, live) })
	live.Offer("tok", snap)

	ctx := context.Background()
	live.tick(ctx)
	live.tick(ctx)
	if got := source.calls.Load(); got != 2 {
		t.Fatalf("two ticks over two leases took %d source snapshots, want one per tick (2)", got)
	}

	// Default AutoListen=false must skip observed leases in LiveSync.tick while
	// still processing active managed leases.
	defaultCfg := cfg
	defaultCfg.AutoListen = false
	defaultSource := &countingSource{items: []sessions.Session{itemA, itemB}}
	defaultLive := NewLiveSync(defaultCfg, protocol, defaultSource, lookupHub{snap: snap}, adapters)
	t.Cleanup(func() { closeTestPreparations(t, defaultLive) })
	defaultLive.Offer("tok", snap)
	defaultLive.tick(ctx)
	if got := defaultSource.calls.Load(); got != 0 {
		t.Fatalf("AutoListen=false tick over observed leases took %d source snapshots, want 0", got)
	}
	managedSnap := snap
	managedSnap.States = []lineage.State{
		{ID: "lin-a", HistoryHead: lineage.EmptyHead(), Lease: &lineage.Lease{Claim: lineage.Claim{LeaseID: "L-a", Epoch: 1, Runtime: rt, CopyID: "copy-a"}, Mode: "managed", RunID: "run-a"}},
	}
	defaultLive.Offer("tok", managedSnap)
	defaultLive.tick(ctx)
	if got := defaultSource.calls.Load(); got != 1 {
		t.Fatalf("AutoListen=false tick over managed lease took %d source snapshots, want 1", got)
	}

	// Every lease must still resolve to its own native file, including a home
	// spelled through a filesystem alias.
	lookup := live.sourceLookup(ctx, rt.DeviceID)
	for _, tc := range []struct {
		copy lineage.Copy
		want string
	}{{copies[0], itemA.File}, {copies[1], itemB.File}} {
		got, err := lookup.find(tc.copy)
		if err != nil {
			t.Fatalf("lookup %s: %v", tc.copy.ID, err)
		}
		if got.File != tc.want {
			t.Fatalf("lookup %s resolved %q, want %q", tc.copy.ID, got.File, tc.want)
		}
	}
}

// P1-13: findSourceIn matches the exact NativeKey before comparing filesystem
// identity, so a Windows drive-letter casing difference or a symlinked home no
// longer reports "原生会话文件不可用".
func TestFindSourceInMatchesKeyThenFilesystemIdentity(t *testing.T) {
	itemA, homeA := newCaptureClaude(t)
	itemB, homeB := newCaptureClaude(t)
	index := sourceIndex([]sessions.Session{itemA, itemB})
	if len(index[itemA.Key]) != 2 {
		t.Fatalf("the index kept %d entries for the shared key, want 2", len(index[itemA.Key]))
	}

	exact, err := findSourceIn(index, lineage.Copy{NativeKey: itemA.Key, HomeID: homeA})
	if err != nil || exact.File != itemA.File {
		t.Fatalf("exact home match: %+v, %v", exact, err)
	}
	aliased, err := findSourceIn(index, lineage.Copy{NativeKey: itemA.Key, HomeID: homeVariant(t, homeA)})
	if err != nil || aliased.File != itemA.File {
		t.Fatalf("aliased home match: %+v, %v", aliased, err)
	}
	other, err := findSourceIn(index, lineage.Copy{NativeKey: itemA.Key, HomeID: homeB})
	if err != nil || other.File != itemB.File {
		t.Fatalf("the other home must select the other copy: %+v, %v", other, err)
	}
	if _, err := findSourceIn(index, lineage.Copy{NativeKey: "claude:missing", HomeID: homeA}); err == nil {
		t.Fatal("a key absent from the index must stay unavailable")
	}
}

// homeVariant returns another spelling that still names the same directory on
// this platform: Windows drive-letter case, or a symlink elsewhere.
func homeVariant(t *testing.T, home string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		for i := 0; i < len(home); i++ {
			if home[i] == ':' {
				drive := home[:i]
				if drive == strings.ToUpper(drive) {
					return strings.ToLower(drive) + home[i:]
				}
				return strings.ToUpper(drive) + home[i:]
			}
		}
		t.Fatalf("windows home has no drive letter: %q", home)
	}
	link := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(home, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	return link
}
