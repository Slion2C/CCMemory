package runnerengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/live"
)

func statusFor(t *testing.T, l *LiveSync, id string) liveStatus {
	t.Helper()
	s, err := l.loadLiveStatus(id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLiveChannelStatusDeltaBaselineAckCanRebaseToSmallerOffset(t *testing.T) {
	l := &LiveSync{dir: t.TempDir()}
	id := "rebase-status"
	before := liveChannelStatus{AckOffset: 1000, BaselineID: "old"}
	ledger := livesync.Ledger{Offset: 100, LivePublished: "new"}
	if err := (livesync.LedgerStore{Dir: l.dir}).Save(id, ledger); err != nil {
		t.Fatal(err)
	}
	l.recordLiveStatus(id, liveStatusWrite{now: time.Now(), size: 100, beforeDelta: before})
	s := statusFor(t, l, id)
	if s.Delta.LastAck == nil || s.Delta.BaselineID != "new" || s.Delta.GenerationKnown || s.Delta.AckOffset != 100 {
		t.Fatalf("rebase diagnostic: %+v", s.Delta)
	}
}

func TestLiveChannelStatusRejectsForeignOrUnknownDiagnostic(t *testing.T) {
	l := &LiveSync{dir: t.TempDir()}
	for _, raw := range []string{`{"version":1,"lineage":"other"}`, `{"version":99,"lineage":"id"}`} {
		if err := os.WriteFile(l.statusPath("id"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := l.loadLiveStatus("id"); err == nil {
			t.Fatal("foreign/unknown diagnostic accepted")
		}
	}
}

func TestLiveChannelStatusBaselineDoesNotPauseProjectionAndIdleNoResume(t *testing.T) {
	f := newPersistFixture(t, 3)
	l := f.liveFor(t)
	l.store = newRecordingStore()
	now := time.Date(2026, 11, 5, 6, 0, 0, 0, time.UTC)
	ctx := context.Background()
	var output bytes.Buffer
	old := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(old)
	if err := l.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := l.syncLease(ctx, now.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state); !errors.Is(err, ErrNeedBaseline) {
		t.Fatal(err)
	}
	s := statusFor(t, l, f.hub.state.ID)
	if s.Projection.AckOffset != mustSize(t, f.file) || s.Projection.LastAck == nil || s.Projection.HasMore || s.Projection.Error != "" || s.Delta.Error == "" || s.Delta.LastAck != nil {
		t.Fatalf("channels=%+v", s)
	}
	ack := *s.Projection.LastAck
	for i := 3; i < 7; i++ {
		_ = l.syncLease(ctx, now.Add(time.Duration(i)*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	}
	after := statusFor(t, l, f.hub.state.ID)
	if !after.Projection.LastAck.Equal(ack) || after.Delta.Error == "" {
		t.Fatalf("idle changed ACK/error: %+v", after)
	}
	if strings.Contains(output.String(), "resumed") || strings.Contains(output.String(), "实时上传暂停") {
		t.Fatalf("misleading log: %s", &output)
	}
}

func TestLiveChannelStatusProjectionLostAckRestart(t *testing.T) {
	f := newPersistFixture(t, 3)
	l := f.liveFor(t)
	l.store = newRecordingStore()
	ctx := context.Background()
	now := time.Now()
	_ = l.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state)
	f.hub.loseLiveAcks = 1
	_ = l.syncLease(ctx, now.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	s := statusFor(t, l, f.hub.state.ID)
	if s.Projection.Pending != "unacknowledged" || s.Projection.AckOffset != 0 || s.Projection.LastAck != nil || s.Projection.Error == "" {
		t.Fatalf("lost ACK=%+v", s)
	}
	restarted := f.liveFor(t)
	restarted.store = newRecordingStore()
	_ = restarted.syncLease(ctx, now.Add(3*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	_ = restarted.syncLease(ctx, now.Add(5*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	s = statusFor(t, restarted, f.hub.state.ID)
	if s.Projection.AckOffset != mustSize(t, f.file) || s.Projection.LastAck == nil || s.Projection.Error != "" || s.Projection.Pending != "none" {
		t.Fatalf("replay ACK=%+v", s)
	}
}

func TestLiveChannelStatusCapacityRefusesNewProjectionBeforePersistence(t *testing.T) {
	f := newPersistFixture(t, 3)
	l := f.liveFor(t)
	l.store = newRecordingStore()
	l.budgetMax = 1
	ctx := context.Background()
	now := time.Now()
	_ = l.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state)
	_ = l.syncLease(ctx, now.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	s := statusFor(t, l, f.hub.state.ID)
	if s.Projection.Pending != "none" || s.Projection.LastAck != nil || s.Projection.AckOffset != 0 || s.Projection.Error != livesync.ErrBudgetRequestTooLarge.Error() || s.Delta.Pending != "baseline-required" {
		t.Fatalf("new work must be rejected before persistence while existing pending work remains replayable: %+v", s)
	}
}

func TestLiveChannelStatusDiagnosticWriteFailureDoesNotVetoAck(t *testing.T) {
	f := newPersistFixture(t, 3)
	l := f.liveFor(t)
	l.store = newRecordingStore()
	ctx := context.Background()
	now := time.Now()
	if err := os.MkdirAll(l.statusPath(f.hub.state.ID), 0700); err != nil {
		t.Fatal(err)
	}
	_ = l.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state)
	err := l.syncLease(ctx, now.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	if !errors.Is(err, ErrNeedBaseline) {
		t.Fatalf("diagnostic error altered upload result: %v", err)
	}
	state, err := (livesync.ProjectionStore{Dir: l.dir}).LoadState(f.hub.state.ID)
	if err != nil || state.Offset != mustSize(t, f.file) {
		t.Fatalf("ACK lost to diagnostic IO: %+v %v", state, err)
	}
}

// A delta's own error is never cleared just because canonical recovered, even
// when both happen to carry identical text.
func TestLiveStatusDeltaOwnErrorSurvivesCanonicalRecovery(t *testing.T) {
	l := &LiveSync{dir: t.TempDir()}
	id := "prov-own-delta"
	now := time.Now()
	own := errors.New("connection reset")
	l.recordLiveStatus(id, liveStatusWrite{now: now, size: 100, errors: liveChannelErrors{canonical: own, delta: own}})
	s := statusFor(t, l, id)
	if s.Delta.Error != own.Error() || s.Delta.ErrorOrigin != "" {
		t.Fatalf("delta-owned error provenance = %+v", s.Delta)
	}
	l.recordLiveStatus(id, liveStatusWrite{now: now.Add(time.Second), size: 100, canonicalSettled: true})
	s = statusFor(t, l, id)
	if s.Delta.Error != own.Error() || s.Delta.ErrorOrigin != "" {
		t.Fatalf("canonical recovery cleared a delta-owned error: %+v", s.Delta)
	}
	if s.Canonical.Error != "" {
		t.Fatalf("canonical row kept the stale error: %+v", s.Canonical)
	}
}

// A canonical failure mirrored on the delta row is owned by canonical: only a
// successful canonical step clears it, never an idle or preparation-yield pass.
func TestLiveStatusCanonicalMirrorClearsOnlyAfterSettled(t *testing.T) {
	l := &LiveSync{dir: t.TempDir()}
	id := "prov-canonical"
	now := time.Now()
	blocking := errors.New("hub refused the canonical batch")
	l.recordLiveStatus(id, liveStatusWrite{now: now, size: 100, errors: liveChannelErrors{canonical: blocking}})
	s := statusFor(t, l, id)
	if s.Canonical.Error != blocking.Error() {
		t.Fatalf("canonical error missing: %+v", s.Canonical)
	}
	if s.Delta.Error != blocking.Error() || s.Delta.ErrorOrigin != livesync.ErrorOriginCanonical {
		t.Fatalf("canonical mirror provenance = %+v", s.Delta)
	}
	// Idle/yield pass: canonical reported no error, but unsent work remains and
	// canonical was not settled, so both rows keep the unresolved error.
	l.recordLiveStatus(id, liveStatusWrite{now: now.Add(time.Second), size: 100, canonicalPendingWork: true})
	s = statusFor(t, l, id)
	if s.Canonical.Error != blocking.Error() {
		t.Fatalf("idle pass cleared an unresolved canonical error: %+v", s.Canonical)
	}
	if s.Delta.Error != blocking.Error() || s.Delta.ErrorOrigin != livesync.ErrorOriginCanonical {
		t.Fatalf("idle pass cleared the canonical mirror: %+v", s.Delta)
	}
	// A successful canonical step clears canonical and its mirror.
	l.recordLiveStatus(id, liveStatusWrite{now: now.Add(2 * time.Second), size: 100, canonicalSettled: true})
	s = statusFor(t, l, id)
	if s.Canonical.Error != "" || s.Delta.Error != "" || s.Delta.ErrorOrigin != "" {
		t.Fatalf("settled canonical did not clear both rows: canonical=%+v delta=%+v", s.Canonical, s.Delta)
	}
}

// With no unsent canonical work left, an older canonical error is historical and
// clears even without a settled step in this pass.
func TestLiveStatusCanonicalErrorClearsWhenNoPendingWork(t *testing.T) {
	l := &LiveSync{dir: t.TempDir()}
	id := "prov-no-work"
	now := time.Now()
	l.recordLiveStatus(id, liveStatusWrite{now: now, size: 100, errors: liveChannelErrors{canonical: errors.New("budget exhausted")}})
	if s := statusFor(t, l, id); s.Canonical.Error == "" {
		t.Fatal("canonical error missing")
	}
	l.recordLiveStatus(id, liveStatusWrite{now: now.Add(time.Second), size: 100})
	if s := statusFor(t, l, id); s.Canonical.Error != "" {
		t.Fatalf("canonical error without pending work survived: %+v", s.Canonical)
	}
}

func TestLiveChannelStatusSyntheticMultiBatchConvergesAcrossRestart(t *testing.T) {
	f := newPersistFixture(t, 3)
	fh, err := os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1400; i++ {
		_, err = fmt.Fprintln(fh, claudeLine(t, filepath.Join(f.item.Home, "work"), "user", strings.Repeat("bulk", 256)))
		if err != nil {
			t.Fatal(err)
		}
	}
	fh.Close()
	l := f.liveFor(t)
	l.store = newRecordingStore()
	now := time.Now()
	ctx := context.Background()
	var previous int64
	for i := 0; i < 20; i++ {
		_ = l.syncLease(ctx, now.Add(time.Duration(i)*2*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
		s := statusFor(t, l, f.hub.state.ID)
		if s.Projection.AckOffset < previous {
			t.Fatal("projection regressed")
		}
		previous = s.Projection.AckOffset
		if i == 3 {
			l = f.liveFor(t)
			l.store = newRecordingStore()
		}
		if s.Projection.AckOffset == mustSize(t, f.file) {
			if s.Projection.HasMore {
				t.Fatal("ACK at source tail marked backlog")
			}
			t.Logf("sourceBytes=%d ackOffset=%d generation=%d ticks=%d records=1403", s.Projection.SourceOffset, s.Projection.AckOffset, s.Projection.Generation, i+1)
			return
		}
	}
	t.Fatal("bounded source did not converge")
}
