package sqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// prefixProjection builds a projection envelope whose fence names planned rather
// than the current tip. Every other field is valid, so only the fence varies.
func (f *protocolFixture) prefixProjection(claim lineage.Claim, planned lineage.Head, batch string, gen int64, rebase bool, start lineage.LiveCursor, texts ...string) ([]byte, lineage.LiveCursor) {
	f.t.Helper()
	m := lineage.LiveProjectionManifest{
		Schema: lineage.LiveProjectionSchema, Mode: lineage.LiveProjectionMode, BatchID: batch, SourceKey: "codex:session",
		Generation: gen, FileHead: digestOf([]byte("file-head")), Rebase: rebase, Start: start,
		Fence: lineage.LiveFence{LeaseID: claim.LeaseID, ClaimEpoch: claim.Epoch, RuntimeGeneration: claim.Runtime.Generation,
			HeadRecords: planned.Records, HeadHash: planned.Hash},
	}
	cur := start
	for _, text := range texts {
		raw := digestOf([]byte(batch + "\x00" + text))
		rec := lineage.LiveProjectionRecord{RecordID: "rec-" + raw[:16], Offset: cur.Offset, EndOffset: cur.Offset + 10, RawHash: raw,
			Messages: []sessions.SyncedMessage{{Role: "user", Kind: "text", Text: text}}}
		m.Records = append(m.Records, rec)
		cur = lineage.LiveCursor{Offset: rec.EndOffset, Records: cur.Records + 1, Head: chainOf(cur.Head, raw)}
	}
	m.End = cur
	raw, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	return raw, cur
}

// prefixDelta builds a delta envelope whose fence names planned. Its scope is
// the bytes passed in, which the caller must stage as an owned object.
func (f *protocolFixture) prefixDelta(claim lineage.Claim, planned lineage.Head, batch, base string, from, to int64, scope []byte) []byte {
	f.t.Helper()
	m := lineage.LiveDeltaManifest{
		Schema: lineage.LiveDeltaSchema, Mode: lineage.LiveDeltaMode, Recoverable: lineage.LiveDeltaRecoverable, BatchID: batch,
		LineageID: "x0", CopyID: f.ca.ID, BaseManifest: base, BaseOffset: 0, FromOffset: from, ToOffset: to,
		FromPrefix: digestOf([]byte("prefix")), FileHeadHash: digestOf([]byte("file-head")), RawSHA256: digestOf([]byte(batch)), RawSize: to - from,
		ScopeSHA256: digestOf(scope), ScopeSize: int64(len(scope)),
		Fence: lineage.LiveFence{LeaseID: claim.LeaseID, ClaimEpoch: claim.Epoch, RuntimeGeneration: claim.Runtime.Generation,
			HeadRecords: planned.Records, HeadHash: planned.Hash},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}

// prefixPublish plans a live.publish at planned. It sets the prefix fence mode,
// which is the only difference from the exact-head request built by liveRequest.
func (f *protocolFixture) prefixPublish(claim lineage.Claim, kind, batch string, manifest []byte, rebase bool, checkpoint string, planned lineage.Head) lineage.Request {
	f.t.Helper()
	q := f.q("live.publish", claim.Runtime)
	q.Claim = claim
	q.ExpectedHead = planned
	q.Live = lineage.NewLivePublish(kind, batch, manifest, rebase, checkpoint)
	q.Live.FenceMode = lineage.LiveFenceModePrefix
	return q
}

// advanceCanonical appends one canonical record through an ordinary history batch.
// Live publishing never shares this path, so the canonical tip moves independently.
func (f *protocolFixture) advanceCanonical(claim lineage.Claim, line string) lineage.Head {
	f.t.Helper()
	f.apply(f.batch(claim, f.state().HistoryHead, line))
	return f.state().HistoryHead
}

func TestLivePrefixFenceWireNamesAndCapabilityAreAdvertised(t *testing.T) {
	f := newProtocolFixture(t)
	if lineage.CapabilityLivePrefixFence != "live-prefix-fence/v1" || lineage.LiveFenceModePrefix != "prefix-v1" {
		t.Fatalf("wire names changed: capability=%q mode=%q", lineage.CapabilityLivePrefixFence, lineage.LiveFenceModePrefix)
	}
	snap, err := f.svc.Snapshot(context.Background(), actor(f.a))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(snap.Capabilities, lineage.CapabilityLivePrefixFence) {
		t.Fatalf("snapshot does not advertise the prefix fence: %+v", snap.Capabilities)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"capabilities":["live-prefix-fence/v1","live-quota-status/v1","connect-only/v1"]`) {
		t.Fatalf("snapshot JSON does not carry the capabilities: %s", raw)
	}
	if !slices.Contains(snap.Capabilities, lineage.CapabilityLiveQuotaStatus) || lineage.CapabilityLiveQuotaStatus != "live-quota-status/v1" {
		t.Fatalf("snapshot does not advertise the quota status: %+v", snap.Capabilities)
	}
	if !slices.Contains(snap.Capabilities, lineage.CapabilityConnectOnly) {
		t.Fatalf("snapshot does not advertise connect-only: %+v", snap.Capabilities)
	}
}

func TestLivePrefixFenceLeavesExactRequestBytesUnchanged(t *testing.T) {
	sha := digestOf([]byte("abc"))
	exact := lineage.LivePublish{Kind: lineage.KindProjection, BatchID: "b1", Object: lineage.LiveObject{SHA256: sha, Size: 3}, Manifest: []byte("abc")}
	raw, err := json.Marshal(exact)
	if err != nil {
		t.Fatal(err)
	}
	// Without a mode, the encoding has no fenceMode key, so stored batch digests stay the same.
	want := `{"kind":"projection","batchId":"b1","object":{"sha256":"` + sha + `","size":3},"manifest":"YWJj"}`
	if string(raw) != want {
		t.Fatalf("exact encoding changed:\n got %s\nwant %s", raw, want)
	}
	exact.FenceMode = lineage.LiveFenceModePrefix
	raw, err = json.Marshal(exact)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"fenceMode":"prefix-v1"`) {
		t.Fatalf("prefix mode not encoded: %s", raw)
	}
}

func TestLivePrefixFenceProjectionAcceptsPlannedHeadAfterCanonicalAdvance(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	h0 := f.state().HistoryHead

	m1, end1 := f.prefixProjection(claim, h0, "p1", 1, true, lineage.LiveCursor{}, "one", "two")
	q1 := f.prefixPublish(claim, lineage.KindProjection, "p1", m1, true, "ckpt-1", h0)
	f.stage(q1)
	f.advanceCanonical(claim, "{\"canonical\":1}\n")

	h1 := f.state().HistoryHead
	m2, end2 := f.prefixProjection(claim, h1, "p2", 1, false, end1, "three")
	q2 := f.prefixPublish(claim, lineage.KindProjection, "p2", m2, false, "", h1)
	f.stage(q2)
	h2 := f.advanceCanonical(claim, "{\"canonical\":2}\n")

	r1 := f.apply(q1).Live
	if r1 == nil || r1.Authority != lineage.AuthorityHistoryOnly || r1.Canonical || r1.Recoverable || r1.Items != 2 || r1.Records != 2 {
		t.Fatalf("rebase planned at the old head: receipt %+v", r1)
	}
	r2 := f.apply(q2).Live
	if r2 == nil || r2.Canonical || r2.Recoverable || r2.Offset != end2.Offset || r2.Records != 3 {
		t.Fatalf("continuation planned at an older head: receipt %+v", r2)
	}
	st := f.state()
	if st.HistoryHead != h2 || st.Recoverable || st.RecoverableCheckpoint != "" {
		t.Fatalf("live publish changed canonical state: head=%+v want=%+v recoverable=%v", st.HistoryHead, h2, st.Recoverable)
	}
	if n := len(f.items(lineage.KindProjection).Items); n != 3 {
		t.Fatalf("projection items = %d, want 3", n)
	}
}

func TestLivePrefixFenceDeltaAcceptsPlannedHeadAfterCanonicalAdvance(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	base := digestOf([]byte("baseline manifest"))
	f.liveCheckpoint(claim, "ckpt-base", base)
	f.putObject(base, 17, "a", "codex:session", "checkpoint-manifest")
	h0 := f.state().HistoryHead

	scope1 := []byte("{\"n\":1}\n")
	scope2 := []byte("{\"n\":2}\n")
	n1 := int64(len(scope1))
	n2 := n1 + int64(len(scope2))
	d1 := f.prefixDelta(claim, h0, "d1", base, 0, n1, scope1)
	q1 := f.prefixPublish(claim, lineage.KindDelta, "d1", d1, true, "ckpt-base", h0)
	f.stage(q1)
	f.putObject(digestOf(scope1), n1, "a", "codex:session", "event-delta-scope")
	f.advanceCanonical(claim, "{\"canonical\":1}\n")

	h1 := f.state().HistoryHead
	d2 := f.prefixDelta(claim, h1, "d2", base, n1, n2, scope2)
	q2 := f.prefixPublish(claim, lineage.KindDelta, "d2", d2, false, "", h1)
	f.stage(q2)
	f.putObject(digestOf(scope2), int64(len(scope2)), "a", "codex:session", "event-delta-scope")
	h2 := f.advanceCanonical(claim, "{\"canonical\":2}\n")

	r1 := f.apply(q1).Live
	if r1 == nil || r1.Authority != lineage.AuthorityPartial || r1.Canonical || r1.Recoverable || r1.Records != 1 {
		t.Fatalf("baseline delta planned at the old head: receipt %+v", r1)
	}
	r2 := f.apply(q2).Live
	if r2 == nil || r2.Authority != lineage.AuthorityPartial || r2.Canonical || r2.Recoverable || r2.Offset != n2 || r2.Records != 2 {
		t.Fatalf("delta planned at an older head: receipt %+v", r2)
	}
	if f.state().HistoryHead != h2 {
		t.Fatalf("delta publish changed canonical head: %+v", f.state().HistoryHead)
	}
	if got := f.items(lineage.KindDelta); len(got.Items) != 2 {
		t.Fatalf("delta items = %d, want 2", len(got.Items))
	}
}

func TestLivePrefixFenceExactModeStillRejectsSameSituation(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	h0 := f.state().HistoryHead
	m, _ := f.prefixProjection(claim, h0, "p1", 1, true, lineage.LiveCursor{}, "one")
	q := f.prefixPublish(claim, lineage.KindProjection, "p1", m, true, "ckpt-1", h0)
	q.Live.FenceMode = ""
	f.stage(q)
	h1 := f.advanceCanonical(claim, "{\"canonical\":1}\n")

	f.reject(q, lineage.ErrConflict)
	if f.state().HistoryHead != h1 || len(f.items(lineage.KindProjection).Items) != 0 {
		t.Fatal("rejected exact-mode batch changed state")
	}
	// Same bytes, same planned head, prefix mode: only the mode differs, and it is accepted.
	q.Live.FenceMode = lineage.LiveFenceModePrefix
	if r := f.apply(q).Live; r == nil || r.Canonical || r.Recoverable {
		t.Fatalf("prefix mode receipt: %+v", r)
	}
}

func TestLivePrefixFenceRejectsHeadsOutsideCanonicalHistory(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	f.advanceCanonical(claim, "{\"canonical\":1}\n")
	h1 := f.state().HistoryHead
	h2 := f.advanceCanonical(claim, "{\"canonical\":2}\n")

	cases := []struct {
		name    string
		planned lineage.Head
	}{
		{"zero head", lineage.Head{}},
		{"empty count with nonzero offset", lineage.Head{Offset: 5, Records: 0, Hash: lineage.EmptyHead().Hash}},
		{"older count, forged hash", lineage.Head{Offset: h1.Offset, Records: h1.Records, Hash: digestOf([]byte("forged"))}},
		{"older count, forged offset", lineage.Head{Offset: h1.Offset + 1, Records: h1.Records, Hash: h1.Hash}},
		{"older count, offset of a later record", lineage.Head{Offset: h2.Offset, Records: h1.Records, Hash: h1.Hash}},
		{"tip count, forged hash", lineage.Head{Offset: h2.Offset, Records: h2.Records, Hash: digestOf([]byte("forged"))}},
		{"ahead of the tip", lineage.Head{Offset: h2.Offset + 10, Records: h2.Records + 1, Hash: h2.Hash}},
	}
	for i, c := range cases {
		batch := fmt.Sprintf("bad-%d", i)
		m, _ := f.prefixProjection(claim, c.planned, batch, 1, true, lineage.LiveCursor{}, "one")
		q := f.prefixPublish(claim, lineage.KindProjection, batch, m, true, "ckpt-1", c.planned)
		f.stage(q)
		_, err := f.svc.Apply(context.Background(), actor(f.a), q)
		if !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("%s: got %v, want %v", c.name, err, lineage.ErrConflict)
		}
	}
	if n := len(f.items(lineage.KindProjection).Items); n != 0 {
		t.Fatalf("rejected heads wrote %d items", n)
	}
	if f.state().HistoryHead != h2 {
		t.Fatal("rejected heads changed canonical head")
	}

	// Positive control: a real older canonical record is accepted with the same builder.
	m, _ := f.prefixProjection(claim, h1, "good", 1, true, lineage.LiveCursor{}, "one")
	q := f.prefixPublish(claim, lineage.KindProjection, "good", m, true, "ckpt-1", h1)
	f.stage(q)
	if r := f.apply(q).Live; r == nil || r.Records != 1 {
		t.Fatalf("older canonical record rejected: %+v", r)
	}
}

func TestLivePrefixFenceKeepsLeaseEpochAndRuntimeFences(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	h0 := f.state().HistoryHead
	f.advanceCanonical(claim, "{\"canonical\":1}\n")

	// The manifest fence names an old lease, epoch or runtime generation.
	wrongLease := claim
	wrongLease.LeaseID = "other-lease"
	wrongEpoch := claim
	wrongEpoch.Epoch++
	wrongGeneration := claim
	wrongGeneration.Runtime.Generation++
	for i, stale := range []lineage.Claim{wrongLease, wrongEpoch, wrongGeneration} {
		batch := fmt.Sprintf("fence-%d", i)
		m, _ := f.prefixProjection(stale, h0, batch, 1, true, lineage.LiveCursor{}, "one")
		q := f.prefixPublish(claim, lineage.KindProjection, batch, m, true, "ckpt-1", h0)
		f.stage(q)
		f.reject(q, lineage.ErrFenced)
	}

	// The request names a runtime generation that is no longer current.
	m, _ := f.prefixProjection(claim, h0, "runtime-fence", 1, true, lineage.LiveCursor{}, "one")
	runtimeStale := f.prefixPublish(claim, lineage.KindProjection, "runtime-fence", m, true, "ckpt-1", h0)
	runtimeStale.Runtime.Generation++
	f.stage(runtimeStale)
	f.reject(runtimeStale, lineage.ErrFenced)

	// The current lease, with a planned head that is no longer the tip, is accepted.
	m, _ = f.prefixProjection(claim, h0, "current", 1, true, lineage.LiveCursor{}, "one")
	current := f.prefixPublish(claim, lineage.KindProjection, "current", m, true, "ckpt-1", h0)
	f.stage(current)
	f.apply(current)

	// A takeover fences the old lease: a replay with a new request ID and the same
	// request ID both fail, because the owner check runs before the receipt lookup.
	f.clock.Add(120)
	takeover := f.q("observer.register", f.b)
	takeover.WantLease = true
	// The canonical head has moved, so the takeover must name the tip it observes.
	takeover.Base, takeover.LocalHead = f.state().HistoryHead, f.state().HistoryHead
	if got := f.apply(takeover); got.State.Lease == nil || got.State.Lease.Epoch <= claim.Epoch {
		t.Fatalf("takeover did not issue a new epoch: %+v", got.State.Lease)
	}
	replay := current
	replay.RequestID = "old-lease-replay"
	f.reject(replay, lineage.ErrFenced)
	f.reject(current, lineage.ErrFenced)
}

func TestLivePrefixFenceRequiresManifestFenceToNameThePlannedHead(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	h0 := f.state().HistoryHead
	f.advanceCanonical(claim, "{\"canonical\":1}\n")
	h1 := f.advanceCanonical(claim, "{\"canonical\":2}\n")

	// Planned at h0, but the manifest fence names the current tip h1.
	tipFence, _ := f.prefixProjection(claim, h1, "tip-fence", 1, true, lineage.LiveCursor{}, "one")
	q := f.prefixPublish(claim, lineage.KindProjection, "tip-fence", tipFence, true, "ckpt-1", h0)
	f.stage(q)
	f.reject(q, lineage.ErrConflict)

	// Planned at the tip h1, but the manifest fence names the older head h0.
	oldFence, _ := f.prefixProjection(claim, h0, "old-fence", 1, true, lineage.LiveCursor{}, "one")
	q = f.prefixPublish(claim, lineage.KindProjection, "old-fence", oldFence, true, "ckpt-1", h1)
	f.stage(q)
	f.reject(q, lineage.ErrConflict)

	// The fence hash is forged at the planned count.
	forged := lineage.Head{Offset: h0.Offset, Records: h0.Records, Hash: digestOf([]byte("forged"))}
	forgedFence, _ := f.prefixProjection(claim, forged, "forged-fence", 1, true, lineage.LiveCursor{}, "one")
	q = f.prefixPublish(claim, lineage.KindProjection, "forged-fence", forgedFence, true, "ckpt-1", h0)
	f.stage(q)
	f.reject(q, lineage.ErrConflict)

	if n := len(f.items(lineage.KindProjection).Items); n != 0 {
		t.Fatalf("mismatched fences wrote %d items", n)
	}
	// Positive control: a fence that names the planned tip is accepted.
	ok, _ := f.prefixProjection(claim, h1, "tip-ok", 1, true, lineage.LiveCursor{}, "one")
	q = f.prefixPublish(claim, lineage.KindProjection, "tip-ok", ok, true, "ckpt-1", h1)
	f.stage(q)
	f.apply(q)
}

func TestLivePrefixFenceRejectsUnknownModes(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	f.advanceCanonical(claim, "{\"canonical\":1}\n")
	tip := f.state().HistoryHead

	// The planned head is the tip, so only the mode can make these requests fail.
	m, _ := f.prefixProjection(claim, tip, "modes", 1, true, lineage.LiveCursor{}, "one")
	// One staged object serves every attempt, because the bytes are identical.
	f.stage(f.prefixPublish(claim, lineage.KindProjection, "modes", m, true, "ckpt-1", tip))
	for _, mode := range []string{"prefix-v2", "PREFIX-V1", "exact", " prefix-v1", "prefix"} {
		q := f.prefixPublish(claim, lineage.KindProjection, "modes", m, true, "ckpt-1", tip)
		q.Live.FenceMode = mode
		_, err := f.svc.Apply(context.Background(), actor(f.a), q)
		if !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("mode %q: got %v, want %v", mode, err, lineage.ErrConflict)
		}
	}
	if n := len(f.items(lineage.KindProjection).Items); n != 0 {
		t.Fatalf("unknown modes wrote %d items", n)
	}
	// The empty mode with the same bytes is the exact-head default, and it is accepted.
	q := f.prefixPublish(claim, lineage.KindProjection, "modes", m, true, "ckpt-1", tip)
	q.Live.FenceMode = ""
	f.apply(q)
}

func TestLivePrefixFenceReplayReturnsExactReceiptAfterMoreAdvance(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	h0 := f.state().HistoryHead
	m, _ := f.prefixProjection(claim, h0, "p1", 1, true, lineage.LiveCursor{}, "one", "two")
	q := f.prefixPublish(claim, lineage.KindProjection, "p1", m, true, "ckpt-1", h0)
	f.stage(q)
	f.advanceCanonical(claim, "{\"canonical\":1}\n")

	first := f.apply(q)
	firstLive, err := json.Marshal(first.Live)
	if err != nil {
		t.Fatal(err)
	}
	firstResult, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	f.advanceCanonical(claim, "{\"canonical\":2}\n")
	f.advanceCanonical(claim, "{\"canonical\":3}\n")
	tip := f.state().HistoryHead

	// The same request ID returns the stored Apply result, byte for byte.
	again, err := json.Marshal(f.apply(q))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, firstResult) {
		t.Fatalf("same request replay changed bytes:\n got %s\nwant %s", again, firstResult)
	}
	// A new request ID with the same batch returns the stored batch receipt.
	retry := q
	retry.RequestID = "lost-ack-after-advance"
	got, err := json.Marshal(f.apply(retry).Live)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, firstLive) {
		t.Fatalf("batch replay changed receipt bytes:\n got %s\nwant %s", got, firstLive)
	}
	// Switching the mode on a replay changes the digest, so it is a conflict, not a new acceptance.
	exactRetry := retry
	exactRetry.RequestID = "mode-switch"
	lp := *q.Live
	lp.FenceMode = ""
	exactRetry.Live = &lp
	f.reject(exactRetry, lineage.ErrConflict)

	if n := len(f.items(lineage.KindProjection).Items); n != 2 {
		t.Fatalf("replay duplicated items: %d, want 2", n)
	}
	if f.state().HistoryHead != tip {
		t.Fatalf("replay moved canonical head: %+v", f.state().HistoryHead)
	}
}
