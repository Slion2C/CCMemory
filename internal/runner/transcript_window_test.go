package runner_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/sqlite"
)

const windowLineageID = "platform-claude-id"

// decodeLog wraps the Claude adapter and keeps the raw bytes of every record it parses.
type decodeLog struct {
	sessions.TranscriptAdapter
	raw *[]string
}

func (a decodeLog) Decode(raw []byte) ([]sessions.Message, []sessions.Warning) {
	*a.raw = append(*a.raw, string(raw))
	return a.TranscriptAdapter.Decode(raw)
}

// windowLines returns Claude user records from..to inclusive. Each text is
// prefix-NNNNNN, so a decode log can name the record it parsed.
func windowLines(prefix string, from, to int) string {
	var b strings.Builder
	for n := from; n <= to; n++ {
		fmt.Fprintf(&b, `{"type":"user","message":{"role":"user","content":"%s-%06d"}}`+"\n", prefix, n)
	}
	return b.String()
}

func writeWindowFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

type windowFixture struct {
	p       *runner.ProtocolRunner
	inner   *protocolTransport
	rec     *recordingTransport
	item    sessions.Session
	decoded *[]string
}

// newWindowFixture starts a Hub and a bound Runner over a Claude file with the
// given number of records. The Runner's Dir is a temporary directory, so its
// anchors never touch the repository.
func newWindowFixture(t *testing.T, records int) windowFixture {
	t.Helper()
	dir := t.TempDir()
	home := t.TempDir()
	file := filepath.Join(home, "session.jsonl")
	writeWindowFile(t, file, windowLines("rec", 1, records))
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	inner := &protocolTransport{store: store, service: lineage.New(store, lineage.Options{})}
	rec := &recordingTransport{inner: inner}
	decoded := new([]string)
	item := sessions.Session{Key: "native", Agent: "claude", ID: "id", File: file, Home: home, RepoKey: "git:repo"}
	p := &runner.ProtocolRunner{
		Dir:       dir,
		Transport: rec,
		Source:    protocolSource{item},
		Adapters:  map[string]sessions.TranscriptAdapter{"claude": decodeLog{claude.Transcript{}, decoded}},
	}
	if err = p.Bind("a", "runtime-one"); err != nil {
		t.Fatal(err)
	}
	// Close releases the home lock, which must go before TempDir removes the home.
	t.Cleanup(func() { _ = p.Close() })
	return windowFixture{p: p, inner: inner, rec: rec, item: item, decoded: decoded}
}

func (f windowFixture) state(t *testing.T) lineage.State {
	t.Helper()
	return snapshotState(t, f.inner, windowLineageID)
}

func (f windowFixture) step(t *testing.T) {
	t.Helper()
	if err := f.p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
}

// releaseLease gives up the observed lease, as a stopped Runner would, so that a
// fork of this copy is allowed.
func (f windowFixture) releaseLease(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	s := f.state(t)
	if s.Lease == nil {
		t.Fatal("no observed lease to release")
	}
	_, err := f.inner.service.Apply(ctx, protocolActor(), lineage.Request{Version: 1, Action: "observer.release", RequestID: "release-window-test", LineageID: windowLineageID, Runtime: f.p.Runtime(), Copy: lineage.Copy{ID: s.Lease.CopyID}, Claim: s.Lease.Claim})
	if err != nil {
		t.Fatal(err)
	}
}

// forkChild returns the lineage forked from the window test lineage.
func (f windowFixture) forkChild(t *testing.T) lineage.State {
	t.Helper()
	snap, err := f.inner.service.Snapshot(context.Background(), protocolActor())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range snap.States {
		if s.Parent != nil && s.Parent.LineageID == windowLineageID {
			return s
		}
	}
	t.Fatal("no fork child was created")
	return lineage.State{}
}

func forkActions(actions []lineage.Request) []lineage.Request {
	var out []lineage.Request
	for _, q := range actions {
		if q.Action == "fork.create" {
			out = append(out, q)
		}
	}
	return out
}

// TestWindowedStepAdvancesOneWindowPerCallWithoutFork publishes a file longer than
// one window. Each Step must advance by one bounded window, and none may fork.
func TestWindowedStepAdvancesOneWindowPerCallWithoutFork(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.step(t)
	if got := f.state(t).HistoryHead.Records; got != 256 {
		t.Fatalf("first Step published %d records, want one 256-record window", got)
	}
	// A window parses 256 records plus one lookahead record, never the whole file.
	if n := len(*f.decoded); n > 257 {
		t.Fatalf("first Step parsed %d records; a window must stop at 257", n)
	}
	for _, want := range []int64{512, 600, 600} {
		f.step(t)
		if got := f.state(t).HistoryHead.Records; got != want {
			t.Fatalf("Step progressed to %d records, want %d", got, want)
		}
	}
	if forks := forkActions(f.rec.actions); len(forks) != 0 {
		t.Fatalf("progressing a plain file forked %d times", len(forks))
	}
	for _, q := range f.rec.actions {
		if len(q.Lines) > 256 {
			t.Fatalf("%s carried %d lines, above the window limit", q.Action, len(q.Lines))
		}
	}
}

// TestRewrittenNativeFileForksAtCommonHeadIntoNewCopy rewrites the file after the
// Hub holds 512 of its records. The common head is 300. The fork must start there
// and publish the rewritten records as the new copy's history.
func TestRewrittenNativeFileForksAtCommonHeadIntoNewCopy(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.step(t)
	f.step(t)
	if got := f.state(t).HistoryHead.Records; got != 512 {
		t.Fatalf("fixture head %d, want 512", got)
	}
	f.releaseLease(t)
	writeWindowFile(t, f.item.File, windowLines("rec", 1, 300)+windowLines("alt", 301, 700))
	mark := len(f.rec.actions)
	f.step(t)
	forks := forkActions(f.rec.actions[mark:])
	if len(forks) != 1 || forks[0].Base.Records != 300 {
		t.Fatalf("fork requests = %+v, want one fork at record 300", forks)
	}
	child := f.forkChild(t)
	if child.HistoryHead.Records != 556 || child.Parent.Head.Records != 300 {
		t.Fatalf("child head %d, parent covers %d; want 556 and 300", child.HistoryHead.Records, child.Parent.Head.Records)
	}
	if child.Lease == nil || child.Lease.Mode != "observed" {
		t.Fatalf("fork child lease = %+v, want an observed lease", child.Lease)
	}
	if got := f.state(t).HistoryHead.Records; got != 512 {
		t.Fatalf("forking changed the original lineage head to %d", got)
	}
}

// TestNativeFileBehindHubDoesNotFork truncates a file the Hub already holds 512
// records of. The shorter file is a prefix of the Hub, so nothing may fork.
func TestNativeFileBehindHubDoesNotFork(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.step(t)
	f.step(t)
	writeWindowFile(t, f.item.File, windowLines("rec", 1, 100))
	mark := len(f.rec.actions)
	f.step(t)
	if forks := forkActions(f.rec.actions[mark:]); len(forks) != 0 {
		t.Fatalf("a native file behind the Hub forked: %+v", forks)
	}
	s := f.state(t)
	if s.HistoryHead.Records != 512 || s.Lease == nil {
		t.Fatalf("behind-Hub file changed authority: head %d lease %v", s.HistoryHead.Records, s.Lease)
	}
}

// TestCanResumeLocalFollowsHubHeadAndLeasePolicy covers a file that is current,
// a file that is ahead of the Hub, and a file whose lease belongs to another runtime.
func TestCanResumeLocalFollowsHubHeadAndLeasePolicy(t *testing.T) {
	ctx := context.Background()
	f := newWindowFixture(t, 300)
	f.step(t)
	f.step(t)
	s := f.state(t)
	copy := lineage.Copy{ID: s.Lease.CopyID}
	if ok, err := f.p.CanResumeLocal(ctx, f.item, copy, s); err != nil || !ok {
		t.Fatalf("current file: ok=%v err=%v", ok, err)
	}
	writeWindowFile(t, f.item.File, windowLines("rec", 1, 310))
	if ok, err := f.p.CanResumeLocal(ctx, f.item, copy, s); err != nil || !ok {
		t.Fatalf("ahead file with the same runtime lease: ok=%v err=%v", ok, err)
	}
	unleased := s
	unleased.Lease = nil
	if ok, err := f.p.CanResumeLocal(ctx, f.item, copy, unleased); err != nil || !ok {
		t.Fatalf("ahead file without a lease: ok=%v err=%v", ok, err)
	}
	foreign := s
	lease := *s.Lease
	lease.Runtime.ID = "runtime-other"
	foreign.Lease = &lease
	if ok, err := f.p.CanResumeLocal(ctx, f.item, copy, foreign); err != nil || ok {
		t.Fatalf("ahead file under another runtime's lease accepted: ok=%v err=%v", ok, err)
	}
}

// TestCanResumeLocalRejectsSameSizeRewriteWithRestoredMtime rewrites every record to
// the same length and restores the mtime. Metadata alone must not pass the copy.
func TestCanResumeLocalRejectsSameSizeRewriteWithRestoredMtime(t *testing.T) {
	ctx := context.Background()
	f := newWindowFixture(t, 300)
	f.step(t)
	f.step(t)
	s := f.state(t)
	copy := lineage.Copy{ID: s.Lease.CopyID}
	info, err := os.Stat(f.item.File)
	if err != nil {
		t.Fatal(err)
	}
	writeWindowFile(t, f.item.File, windowLines("ref", 1, 300))
	if err = os.Chtimes(f.item.File, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.p.CanResumeLocal(ctx, f.item, copy, s); err != nil || ok {
		t.Fatalf("same-size rewrite with restored mtime accepted: ok=%v err=%v", ok, err)
	}
}

// TestRestartedRunnerDoesNotDecodeAcknowledgedPrefix restarts the Runner after the
// Hub acknowledged its first window. The next window must parse only new records.
func TestRestartedRunnerDoesNotDecodeAcknowledgedPrefix(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.step(t)
	if got := f.state(t).HistoryHead.Records; got != 256 {
		t.Fatalf("first window published %d records, want 256", got)
	}
	if err := f.p.Close(); err != nil {
		t.Fatal(err)
	}
	*f.decoded = nil
	next := &runner.ProtocolRunner{Dir: f.p.Dir, Transport: f.rec, Source: f.p.Source, Adapters: f.p.Adapters}
	if err := next.Bind("a", "restarted-observer"); err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := next.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if got := f.state(t).HistoryHead.Records; got != 512 {
		t.Fatalf("restarted Step published %d records, want 512", got)
	}
	parsed := false
	for _, raw := range *f.decoded {
		for n := 1; n <= 256; n++ {
			if strings.Contains(raw, fmt.Sprintf(`"rec-%06d"`, n)) {
				t.Fatalf("acknowledged record %d was decoded again after restart", n)
			}
		}
		parsed = parsed || strings.Contains(raw, `"rec-000257"`)
	}
	if !parsed {
		t.Fatal("restarted Step did not parse the next window")
	}
}
