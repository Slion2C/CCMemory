package runnerengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

const schedKB = int64(1 << 10)

var schedT0 = time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)

type schedClock struct{ at time.Time }

func (c *schedClock) now() time.Time { return c.at }

type schedNop struct{}

func (schedNop) PutFile(context.Context, string, string) (string, error) { return "", nil }

type schedSend struct {
	id liveFlowID
	n  int64
	at time.Time
}
type schedWork struct {
	queue map[liveFlowID][]int64
	fail  map[liveFlowID]error
	sent  []schedSend
}

func newSchedWork() *schedWork {
	return &schedWork{queue: map[liveFlowID][]int64{}, fail: map[liveFlowID]error{}}
}
func (w *schedWork) enqueue(id, ch string, sizes ...int64) {
	f := liveFlowID{id, ch}
	w.queue[f] = append(w.queue[f], sizes...)
}
func (w *schedWork) sentBy(id, ch string) int64 {
	var n int64
	for _, s := range w.sent {
		if s.id == (liveFlowID{id, ch}) {
			n += s.n
		}
	}
	return n
}
func (w *schedWork) flows(l *LiveSync, channels ...string) []liveFlow {
	var fs []liveFlow
	for _, ch := range channels {
		channel := ch
		fs = append(fs, liveFlow{channel: channel,
			backlog: func(t *liveTurn) bool { return len(w.queue[liveFlowID{t.s.ID, channel}]) > 0 },
			run: func(ctx context.Context, t *liveTurn) error {
				id := liveFlowID{t.s.ID, channel}
				if err := w.fail[id]; err != nil {
					return err
				}
				q := w.queue[id]
				if err := l.chargeLive(q[0]); err != nil {
					return err
				}
				w.queue[id] = q[1:]
				w.sent = append(w.sent, schedSend{id, q[0], l.now()})
				return nil
			}})
	}
	return fs
}
func schedSizes(n int, size int64) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = size
	}
	return out
}
func schedTurns(ids ...string) []*liveTurn {
	var ts []*liveTurn
	for _, id := range ids {
		ts = append(ts, &liveTurn{s: lineage.State{ID: id}, store: schedNop{}, skip: map[string]bool{}})
	}
	return ts
}
func newSchedWorker(dir string, budget int64, c *schedClock) *LiveSync {
	return &LiveSync{dir: dir, budgetMax: budget, clock: c.now}
}
func schedPasses(t *testing.T, l *LiveSync, w *schedWork, c *schedClock, step time.Duration, n int, ids []string, channels ...string) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := l.runRoundsWithFlows(context.Background(), schedTurns(ids...), w.flows(l, channels...)); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
		c.at = c.at.Add(step)
	}
}
func schedFileBytes(t *testing.T, dir string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "budget.json"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func schedUsed(t *testing.T, dir string) int64 {
	t.Helper()
	var st struct {
		Used int64 `json:"used"`
	}
	if err := json.Unmarshal(schedFileBytes(t, dir), &st); err != nil {
		t.Fatal(err)
	}
	return st.Used
}

func TestSchedHierarchicalEqualLineagesRegardlessOfChannelCount(t *testing.T) {
	clk := &schedClock{schedT0}
	l := newSchedWorker(t.TempDir(), 1<<30, clk)
	w := newSchedWork()
	for _, ch := range []string{"canonical", "delta", "projection"} {
		w.enqueue("A", ch, schedSizes(1000, 1000)...)
	}
	w.enqueue("B", "canonical", schedSizes(1000, 1000)...)
	schedPasses(t, l, w, clk, time.Second, 10, []string{"A", "B"}, "canonical", "delta", "projection")
	a, b := int64(0), int64(0)
	channels := map[string]int64{}
	for _, s := range w.sent {
		if s.id.lineage == "A" {
			a += s.n
			channels[s.id.channel] += s.n
		} else {
			b += s.n
		}
		if absSched(a-b) > 1000 {
			t.Fatalf("root service skew: A=%d B=%d", a, b)
		}
	}
	if a == 0 || b == 0 {
		t.Fatal("a continuously ready lineage starved")
	}
	for _, x := range []string{"canonical", "delta", "projection"} {
		for _, y := range []string{"canonical", "delta", "projection"} {
			if absSched(channels[x]-channels[y]) > 1000 {
				t.Fatalf("channel skew %v", channels)
			}
		}
	}
	if schedUsed(t, l.dir) != a+b {
		t.Fatal("hard usage and service attempts disagree")
	}
}
func absSched(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

func TestSchedRequestBoundaryYieldsBeforeSecondAttempt(t *testing.T) {
	clk := &schedClock{schedT0}
	l := newSchedWorker(t.TempDir(), 1<<30, clk)
	calls := 0
	f := liveFlow{channel: "delta", run: func(context.Context, *liveTurn) error {
		if l.unitLimit != liveMaxUnitBytes {
			t.Fatalf("soft request fitting cap = %d", l.unitLimit)
		}
		for i := 0; i < 10; i++ {
			if err := l.chargeBlob(4 * schedKB); err != nil {
				return err
			}
			calls++
		}
		return nil
	}}
	spent, err := l.runUnit(context.Background(), schedTurns("A")[0], liveFlowID{"A", "delta"}, f)
	if err != nil || spent != 4*schedKB || calls != 1 {
		t.Fatalf("unit did not stop at one request: spent=%d calls=%d err=%v", spent, calls, err)
	}
	if schedUsed(t, l.dir) != spent {
		t.Fatal("second unsent request was charged")
	}
}

func TestSchedLargeSelectedRequestProtectsNextWindow(t *testing.T) {
	clk := &schedClock{schedT0}
	l := newSchedWorker(t.TempDir(), 1000, clk)
	w := newSchedWork()
	w.enqueue("A", "canonical", 800, 800)
	w.enqueue("B", "canonical", schedSizes(100, 100)...)
	schedPasses(t, l, w, clk, time.Second, 1, []string{"A", "B"}, "canonical")
	before := append([]schedSend(nil), w.sent...)
	// In the exhausted window, repeated ticks cannot turn a future large packet
	// into an endless stream of small packets or forgive previous service.
	schedPasses(t, l, w, clk, time.Second, 100, []string{"A", "B"}, "canonical")
	if !reflect.DeepEqual(before, w.sent) {
		t.Fatal("a protected request was bypassed within its refused window")
	}
	clk.at = schedT0.Add(time.Hour)
	schedPasses(t, l, w, clk, time.Second, 1, []string{"A", "B"}, "canonical")
	if len(w.sent) <= len(before) {
		t.Fatal("fresh window made no progress")
	}
	// Both lineages must continue receiving service; exact equal bytes are not
	// possible at every boundary with 800-byte and 100-byte atomic requests.
	for i := 2; i < 8 && len(w.queue[liveFlowID{"A", "canonical"}]) > 0; i++ {
		clk.at = schedT0.Add(time.Duration(i) * time.Hour)
		schedPasses(t, l, w, clk, time.Second, 1, []string{"A", "B"}, "canonical")
	}
	if w.sentBy("A", "canonical") != 1600 {
		t.Fatal("large legal request starved")
	}
}

func TestSchedIdleAndRefusedTicksPreserveUsage(t *testing.T) {
	clk := &schedClock{schedT0}
	l := newSchedWorker(t.TempDir(), 1000, clk)
	w := newSchedWork()
	w.enqueue("A", "canonical", 1000, 1000)
	schedPasses(t, l, w, clk, time.Second, 1, []string{"A"}, "canonical")
	before := schedUsed(t, l.dir)
	schedPasses(t, l, w, clk, time.Second, 100, []string{"A"}, "canonical")
	if schedUsed(t, l.dir) != before || len(w.sent) != 1 {
		t.Fatal("refused ticks changed charged usage")
	}
	delete(w.queue, liveFlowID{"A", "canonical"})
	raw := schedFileBytes(t, l.dir)
	schedPasses(t, l, w, clk, time.Second, 100, []string{"A"}, "canonical")
	if !bytes.Equal(raw, schedFileBytes(t, l.dir)) {
		t.Fatal("idle flow accrued service or changed state")
	}
}

func TestSchedWindowAliasIndependentOfTickPeriod(t *testing.T) {
	for _, step := range []time.Duration{2 * time.Minute, 5 * time.Second, 7 * time.Second} {
		t.Run(step.String(), func(t *testing.T) {
			clk := &schedClock{schedT0}
			w := newSchedWork()
			w.enqueue("A", "canonical", schedSizes(10, 1000)...)
			w.enqueue("C", "canonical", schedSizes(10, 1000)...)
			l := newSchedWorker(t.TempDir(), 1000, clk)
			end := schedT0.Add(3*time.Hour + 30*time.Minute)
			for clk.at.Before(end) {
				schedPasses(t, l, w, clk, step, 1, []string{"A", "C"}, "canonical")
			}
			var s strings.Builder
			for _, x := range w.sent {
				s.WriteString(x.id.lineage)
			}
			if s.String() != "ACAC" {
				t.Fatalf("sender order %q", s.String())
			}
		})
	}
}

func TestSchedRestartEveryPassMatchesContinuousRun(t *testing.T) {
	seed := func(w *schedWork) {
		for _, id := range []string{"A", "C"} {
			for _, ch := range []string{"canonical", "delta"} {
				for i := 0; i < 30; i++ {
					w.enqueue(id, ch, 1000+int64((len(ch)+i)*7919%9000))
				}
			}
		}
	}
	run := func(restart bool) []schedSend {
		clk := &schedClock{schedT0}
		w := newSchedWork()
		seed(w)
		dir := t.TempDir()
		l := newSchedWorker(dir, 40*schedKB, clk)
		for i := 0; i < 150; i++ {
			if restart {
				l = newSchedWorker(dir, 40*schedKB, clk)
			}
			schedPasses(t, l, w, clk, time.Minute, 1, []string{"A", "C"}, "canonical", "delta")
		}
		return w.sent
	}
	if got, want := run(true), run(false); len(got) == 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("restart changed reservations: %d vs %d", len(got), len(want))
	}
}

func TestSchedCorruptStateFailsClosed(t *testing.T) {
	cases := map[string]struct{ file, raw string }{
		"legacygarbage": {liveSchedFile, "not json"},
		"legacyversion": {liveSchedFile, `{"version":9,"windowStart":"2026-11-06T09:00:00Z","windowSeq":1}`},
		"budgetgarbage": {"budget.json", "not json"},
		"negativeusage": {"budget.json", `{"windowStart":"2026-11-06T09:00:00Z","used":-1}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.file)
			if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			clk := &schedClock{schedT0}
			l := newSchedWorker(dir, 1<<20, clk)
			w := newSchedWork()
			w.enqueue("A", "canonical", 1000)
			if err := l.runRoundsWithFlows(context.Background(), schedTurns("A"), w.flows(l, "canonical")); err == nil {
				t.Fatal("corrupt state accepted")
			}
			if len(w.sent) != 0 {
				t.Fatal("corrupt state allowed network attempt")
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) != tc.raw {
				t.Fatalf("corrupt input overwritten: %v", err)
			}
		})
	}
}

func TestSchedSaveFailureSendsNothing(t *testing.T) {
	clk := &schedClock{schedT0}
	dir := t.TempDir()
	l := newSchedWorker(dir, 1<<20, clk)
	w := newSchedWork()
	w.enqueue("A", "canonical", schedSizes(100, 1000)...)
	schedPasses(t, l, w, clk, time.Second, 1, []string{"A"}, "canonical")
	before := len(w.sent)
	path := filepath.Join(dir, "budget.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := l.runRoundsWithFlows(context.Background(), schedTurns("A"), w.flows(l, "canonical")); err == nil {
		t.Fatal("unreadable atomic state accepted")
	}
	if len(w.sent) != before {
		t.Fatal("send happened without a durable reservation")
	}
}

func TestSchedChannelErrorsStayInTheirFlow(t *testing.T) {
	clk := &schedClock{schedT0}
	l := newSchedWorker(t.TempDir(), 1<<20, clk)
	w := newSchedWork()
	for _, ch := range []string{"canonical", "delta", "projection"} {
		w.enqueue("A", ch, schedSizes(3, 1000)...)
	}
	w.enqueue("C", "canonical", schedSizes(3, 1000)...)
	w.fail[liveFlowID{"A", "canonical"}] = errors.New("source unreadable")
	schedPasses(t, l, w, clk, time.Second, 2, []string{"A", "C"}, "canonical", "delta", "projection")
	for _, id := range []liveFlowID{{"A", "delta"}, {"A", "projection"}, {"C", "canonical"}} {
		if w.sentBy(id.lineage, id.channel) != 3000 {
			t.Fatalf("sibling blocked: %v", id)
		}
	}
	if w.sentBy("A", "canonical") != 0 || schedUsed(t, l.dir) != 9000 {
		t.Fatal("failed flow consumed another channel's service")
	}
}

func TestSyncLeaseUnknownCopyIsNoOp(t *testing.T) {
	clk := &schedClock{schedT0}
	l := newSchedWorker(t.TempDir(), 1<<20, clk)
	s := lineage.State{ID: "A", Lease: &lineage.Lease{Claim: lineage.Claim{CopyID: "missing"}}}
	if err := l.syncLease(context.Background(), schedT0, "tok", lineage.Snapshot{}, s); err != nil {
		t.Fatal(err)
	}
}

func TestSchedMaxInt64BudgetDoesNotOverflow(t *testing.T) {
	clk := &schedClock{schedT0}
	l := newSchedWorker(t.TempDir(), math.MaxInt64, clk)
	w := newSchedWork()
	w.enqueue("A", "canonical", 10*schedKB, 10*schedKB)
	schedPasses(t, l, w, clk, time.Second, 1, []string{"A"}, "canonical")
	if w.sentBy("A", "canonical") != 20*schedKB || schedUsed(t, l.dir) != 20*schedKB {
		t.Fatal("max-int capacity overflowed")
	}
}

func TestSchedChargeOutsideUnitDoesNotWriteLegacyState(t *testing.T) {
	clk := &schedClock{schedT0}
	l := newSchedWorker(t.TempDir(), 1<<20, clk)
	if err := l.chargeLive(1000); err != nil {
		t.Fatal(err)
	}
	if schedUsed(t, l.dir) != 1000 {
		t.Fatal("unaffiliated reservation not counted")
	}
	if _, err := os.Stat(filepath.Join(l.dir, liveSchedFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy scheduler written: %v", err)
	}
}
