package runnerengine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// persistFixture is one leased Claude session served by growthHub, with the
// given number of user records on disk.
type persistFixture struct {
	cfg  Config
	hub  *growthHub
	item sessions.Session
	rt   lineage.Runtime
	copy lineage.Copy
	file string
}

func newPersistFixture(t *testing.T, records int) persistFixture {
	t.Helper()
	item, home := newCaptureClaude(t)
	cwd := filepath.Join(home, "work")
	var lines []string
	for i := 0; i < records; i++ {
		lines = append(lines, claudeLine(t, cwd, "user", fmt.Sprintf("message %d", i)))
	}
	if err := os.WriteFile(item.File, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evalHome, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	rt := lineage.Runtime{DeviceID: "dev-persist", ID: "rt-persist", Generation: 1}
	c := lineage.Copy{ID: "copy-persist", DeviceID: rt.DeviceID, NativeKey: item.Key, HomeID: evalHome, LineageID: "lin-persist"}
	state := lineage.State{ID: "lin-persist", HistoryHead: lineage.EmptyHead(), Lease: &lineage.Lease{
		Claim: lineage.Claim{LeaseID: "L-persist", Epoch: 1, Runtime: rt, CopyID: c.ID}, Mode: "observed", RunID: "run-persist",
	}}
	return persistFixture{
		cfg: Config{
			DataDir: t.TempDir(), State: agentstate.New(claude.State{}, codex.State{}),
			DeltaInterval: 60 * 1e9, DeltaBytesPerHour: 1 << 30,
			// The live-sync fixture keeps the channel set and canonical timing the
			// original tests were written against. Projection is opt-in in
			// production; tests that prove the default-off behaviour construct
			// their own Config.
			CanonicalInterval: 60 * 1e9, LiveProjection: true, AutoListen: true,
		},
		hub:  &growthHub{state: state, rt: rt, copy: c},
		item: item, rt: rt, copy: c, file: item.File,
	}
}

// liveFor builds a worker over the fixture's data directory. A new call models a
// process restart, because all durable state lives in the data directory.
func (f persistFixture) liveFor(t *testing.T) *LiveSync {
	t.Helper()
	src := fixedSource{items: []sessions.Session{f.item}}
	adapters := map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}}
	p := runnerProtocol(f.cfg, src, nil, nil, adapters)
	p.Publish = func(context.Context, string, runner.ProtocolReceipt) error { return nil }
	p.Transport = f.hub
	live := NewLiveSync(f.cfg, p, src, f.hub, adapters)
	t.Cleanup(func() { closeTestPreparations(t, live) })
	return live
}

// closeTestPreparations stops a test worker's preparation goroutines within a bounded
// deadline. Tests call tick directly, so Run's own shutdown never runs for them.
func closeTestPreparations(t *testing.T, l *LiveSync) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := l.closePreparations(ctx); err != nil {
		t.Errorf("close live preparations: %v", err)
	}
}

// A committed batch whose ACK is lost is replayed after a restart with the same
// batch ID, record lines and expectedHead. The liveHub applies it once.
func TestCanonicalLostAckReplaysSameBatchAfterRestart(t *testing.T) {
	f := newPersistFixture(t, 3)
	ctx := context.Background()
	f.hub.loseAck = true
	first := f.liveFor(t)
	err := first.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0)
	if err == nil {
		t.Fatal("a lost ACK must surface as an error")
	}
	t.Logf("first flush error: %v; batches=%v", err, f.hub.batchIDs)
	if _, err := os.Stat(first.canonicalTaskPath(f.hub.state.ID)); err != nil {
		t.Fatalf("the batch must stay durable until ACK: %v", err)
	}
	bytesAfterLoss := f.hub.bodyBytes

	restarted := f.liveFor(t)
	if err := restarted.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(restarted.canonicalTaskPath(f.hub.state.ID)); !os.IsNotExist(err) {
		t.Fatal("an acknowledged batch must be removed")
	}
	if len(f.hub.batchIDs) < 2 || f.hub.batchIDs[0] != f.hub.batchIDs[1] {
		t.Fatalf("the replay must reuse the batch ID: %v", f.hub.batchIDs)
	}
	if f.hub.bodyBytes != bytesAfterLoss {
		t.Fatalf("the replayed batch was applied twice: %d then %d bytes", bytesAfterLoss, f.hub.bodyBytes)
	}
	scan := readLocalScan(t, f.file)
	if f.hub.state.HistoryHead != scan.Heads[len(scan.Heads)-1] {
		t.Fatal("the liveHub head must reach the local tail after the replay")
	}
}

// A persisted request from an older lease is discarded. It must never be
// replayed under the current lease.
func TestCanonicalStaleLeaseTaskIsDiscarded(t *testing.T) {
	f := newPersistFixture(t, 2)
	ctx := context.Background()
	live := f.liveFor(t)
	old := lineage.Request{
		Version: lineage.Version, Action: "history.batch", BatchID: "stale-batch", LineageID: f.hub.state.ID,
		Runtime: f.rt, Copy: f.copy, Claim: lineage.Claim{LeaseID: "L-old", Epoch: 0, Runtime: f.rt, CopyID: f.copy.ID},
		ExpectedHead: lineage.EmptyHead(), Lines: []string{"{}"},
	}
	if err := live.saveCanonicalTask(f.hub.state.ID, old); err != nil {
		t.Fatal(err)
	}
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatal(err)
	}
	for _, id := range f.hub.batchIDs {
		if id == "stale-batch" {
			t.Fatal("a request from an old lease was replayed under the current lease")
		}
	}
	if _, err := os.Stat(live.canonicalTaskPath(f.hub.state.ID)); !os.IsNotExist(err) {
		t.Fatal("the stale task must be removed")
	}
}

func readLocalScan(t *testing.T, file string) lineage.Transcript {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scan, err := lineage.ReadTranscript(context.Background(), f, claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	return scan
}
