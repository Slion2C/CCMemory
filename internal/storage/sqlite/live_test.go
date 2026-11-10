package sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// chainOf mirrors the projection chain: sha256(prev + "\n" + rawHash).
func chainOf(prev, raw string) string { return digestOf([]byte(prev + "\n" + raw)) }

// putObject records a staged CAS object owned by one device session, as the
// blob upload path does for a copy in the lineage repository.
func (f *protocolFixture) putObject(sha string, size int64, device, nativeKey, kind string) {
	f.t.Helper()
	ctx := context.Background()
	if _, err := f.store.write.ExecContext(ctx, `INSERT OR IGNORE INTO blob_objects(sha256,size,created_at) VALUES(?,?,?)`, sha, size, now()); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.write.ExecContext(ctx, `INSERT INTO blob_refs(sha256,repo_key,project,session_key,owner_device_id,kind,created_at) VALUES(?,?,?,?,?,?,?)`,
		sha, "git:host/org/repo", "project", "device:"+device+":"+nativeKey, device, kind, now()); err != nil {
		f.t.Fatal(err)
	}
}

// liveCheckpoint adds a checkpoint row to the lineage. Checkpoint capture has its
// own tests; live rebases only need a reference that belongs to the copy.
func (f *protocolFixture) liveCheckpoint(claim lineage.Claim, id, manifest string) {
	f.t.Helper()
	err := f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		s, err := tx.State("x0")
		if err != nil {
			return err
		}
		s.Checkpoints[id] = lineage.Checkpoint{ID: id, Claim: claim, CoversThrough: lineage.EmptyHead(), Manifest: manifest,
			Recoverability: "partial", CaptureMode: "live", NativeCut: lineage.NativeCut{AdapterVersion: "test", Hash: digestOf(nil)}}
		return tx.PutState(s)
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *protocolFixture) projectionManifest(claim lineage.Claim, batch string, gen int64, rebase bool, start lineage.LiveCursor, texts ...string) ([]byte, lineage.LiveCursor) {
	f.t.Helper()
	head := f.state().HistoryHead
	m := lineage.LiveProjectionManifest{
		Schema: lineage.LiveProjectionSchema, Mode: lineage.LiveProjectionMode, BatchID: batch, SourceKey: "codex:session",
		Generation: gen, FileHead: digestOf([]byte("file-head")), Rebase: rebase, Start: start,
		Fence: lineage.LiveFence{LeaseID: claim.LeaseID, ClaimEpoch: claim.Epoch, RuntimeGeneration: claim.Runtime.Generation, HeadRecords: head.Records, HeadHash: head.Hash},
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

func (f *protocolFixture) deltaManifest(claim lineage.Claim, batch, base string, from, to int64, scope []byte, deps ...lineage.LiveDependency) []byte {
	f.t.Helper()
	head := f.state().HistoryHead
	m := lineage.LiveDeltaManifest{
		Schema: lineage.LiveDeltaSchema, Mode: lineage.LiveDeltaMode, Recoverable: lineage.LiveDeltaRecoverable, BatchID: batch,
		LineageID: "x0", CopyID: f.ca.ID, BaseManifest: base, BaseOffset: 0, FromOffset: from, ToOffset: to,
		FromPrefix: digestOf([]byte("prefix")), FileHeadHash: digestOf([]byte("file-head")), RawSHA256: digestOf([]byte(batch)), RawSize: to - from,
		ScopeSHA256: digestOf(scope), ScopeSize: int64(len(scope)), DependencyUpdates: deps,
		Fence: lineage.LiveFence{LeaseID: claim.LeaseID, ClaimEpoch: claim.Epoch, RuntimeGeneration: claim.Runtime.Generation, HeadRecords: head.Records, HeadHash: head.Hash},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}

// liveRequest builds a live.publish from the runtime's copy and the current
// canonical head. stage(q) must run before Apply to make the objects exist.
func (f *protocolFixture) liveRequest(claim lineage.Claim, kind, batch string, manifest []byte, rebase bool, checkpoint string) lineage.Request {
	q := f.q("live.publish", claim.Runtime)
	q.Claim = claim
	q.ExpectedHead = f.state().HistoryHead
	q.Live = lineage.NewLivePublish(kind, batch, manifest, rebase, checkpoint)
	return q
}

func (f *protocolFixture) stage(q lineage.Request) {
	f.t.Helper()
	kind := "history-projection"
	if q.Live.Kind == lineage.KindDelta {
		kind = "event-delta"
	}
	f.putObject(q.Live.Object.SHA256, q.Live.Object.Size, "a", "codex:session", kind)
}

func (f *protocolFixture) items(kind string) lineage.LivePage {
	f.t.Helper()
	page, err := f.svc.LiveItems(context.Background(), actor(f.a), "x0", kind, 0, 256)
	if err != nil {
		f.t.Fatal(err)
	}
	return page
}

func TestLivePublishProjectionChainsWithoutMovingCanonicalHead(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	before := f.state()

	m1, end1 := f.projectionManifest(claim, "p1", 1, true, lineage.LiveCursor{}, "one", "two")
	q1 := f.liveRequest(claim, lineage.KindProjection, "p1", m1, true, "ckpt-1")
	f.stage(q1)
	r1 := f.apply(q1).Live
	if r1 == nil || r1.Authority != lineage.AuthorityHistoryOnly || r1.Canonical || r1.Recoverable || r1.Items != 2 || r1.Records != 2 {
		t.Fatalf("rebase receipt: %+v", r1)
	}
	st := f.state()
	if st.HistoryHead != before.HistoryHead || st.Recoverable != before.Recoverable || st.RecoverableCheckpoint != before.RecoverableCheckpoint {
		t.Fatalf("live publish moved canonical state: head=%+v recoverable=%v", st.HistoryHead, st.Recoverable)
	}

	m2, end2 := f.projectionManifest(claim, "p2", 1, false, end1, "three")
	q2 := f.liveRequest(claim, lineage.KindProjection, "p2", m2, false, "")
	f.stage(q2)
	if r2 := f.apply(q2).Live; r2 == nil || r2.Offset != end2.Offset || r2.Records != 3 {
		t.Fatalf("chained receipt: %+v", r2)
	}

	// The canonical chain is separate: history.batch still starts from its own head.
	f.apply(f.batch(claim, before.HistoryHead, "{\"canonical\":true}\n"))
	if f.state().HistoryHead.Records != 1 {
		t.Fatalf("canonical head did not advance from its own chain: %+v", f.state().HistoryHead)
	}
	if got := f.items(lineage.KindProjection); len(got.Items) != 3 || got.Items[0].Authority != lineage.AuthorityHistoryOnly {
		t.Fatalf("projection items: %+v", got)
	}
}

func TestLivePublishReplayReturnsOriginalReceiptAfterLostACK(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	m, _ := f.projectionManifest(claim, "p1", 1, true, lineage.LiveCursor{}, "one")
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	q := f.liveRequest(claim, lineage.KindProjection, "p1", m, true, "ckpt-1")
	f.stage(q)
	first := f.apply(q)

	// Same request ID: the Apply receipt returns the stored result.
	if again := f.apply(q); again.Live == nil || *again.Live != *first.Live {
		t.Fatalf("same request changed result: %+v", again.Live)
	}
	// A new request ID with the same batch: the batch receipt returns the stored result.
	retry := q
	retry.RequestID = "lost-ack-retry"
	if got := f.apply(retry); *got.Live != *first.Live {
		t.Fatalf("retry changed receipt: %+v vs %+v", got.Live, first.Live)
	}
	// After canonical history moves on, the lost ACK still resolves to the original receipt.
	f.apply(f.batch(claim, f.state().HistoryHead, "{\"moved\":true}\n"))
	late := q
	late.RequestID = "late-retry"
	if got := f.apply(late); *got.Live != *first.Live {
		t.Fatalf("late replay changed receipt: %+v", got.Live)
	}
	if n := len(f.items(lineage.KindProjection).Items); n != 1 {
		t.Fatalf("replay duplicated items: %d", n)
	}
}

func TestLivePublishRejectsSameBatchWithDifferentContent(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	m, _ := f.projectionManifest(claim, "p1", 1, true, lineage.LiveCursor{}, "one")
	q := f.liveRequest(claim, lineage.KindProjection, "p1", m, true, "ckpt-1")
	f.stage(q)
	f.apply(q)

	other, _ := f.projectionManifest(claim, "p1", 1, true, lineage.LiveCursor{}, "different")
	conflict := f.liveRequest(claim, lineage.KindProjection, "p1", other, true, "ckpt-1")
	f.stage(conflict)
	f.reject(conflict, lineage.ErrConflict)
	if n := len(f.items(lineage.KindProjection).Items); n != 1 {
		t.Fatalf("conflicting batch was written: %d items", n)
	}
}

func TestLivePublishFailsClosedWithoutPartialWrites(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	base := f.state().HistoryHead

	manifest := func(batch string) []byte {
		m, _ := f.projectionManifest(claim, batch, 1, true, lineage.LiveCursor{}, "one", "two")
		return m
	}
	cases := map[string]func(q *lineage.Request){
		"expected head mismatch": func(q *lineage.Request) {
			q.ExpectedHead = lineage.Head{Records: 9, Hash: strings.Repeat("0", 64)}
		},
		"object digest does not match bytes": func(q *lineage.Request) {
			q.Live.Object.SHA256 = digestOf([]byte("other"))
		},
		"object size mismatch": func(q *lineage.Request) { q.Live.Object.Size++ },
		"object not staged": func(q *lineage.Request) {
			q.Live.Object.SHA256 = digestOf([]byte("never staged"))
			q.Live.Manifest = []byte("never staged")
			q.Live.Object.Size = int64(len(q.Live.Manifest))
		},
		"rebase with unknown checkpoint": func(q *lineage.Request) { q.Live.BaselineCheckpointID = "missing" },
		"runtime generation changed":     func(q *lineage.Request) { q.Runtime.Generation++ },
		"run id without managed run":     func(q *lineage.Request) { q.RunID = "run-x" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			q := f.liveRequest(claim, lineage.KindProjection, "bad-"+strings.ReplaceAll(name, " ", "-"), manifest("bad-"+strings.ReplaceAll(name, " ", "-")), true, "ckpt-1")
			f.stage(q)
			mutate(&q)
			_, err := f.svc.Apply(context.Background(), actor(f.a), q)
			if err == nil {
				t.Fatalf("%s was accepted", name)
			}
		})
	}
	if n := len(f.items(lineage.KindProjection).Items); n != 0 {
		t.Fatalf("rejected batches wrote %d items", n)
	}
	if f.state().HistoryHead != base {
		t.Fatal("rejected live batch changed canonical head")
	}
}

func TestLivePublishRequiresObjectOwnedByThisCopy(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	m, _ := f.projectionManifest(claim, "owned", 1, true, lineage.LiveCursor{}, "one")
	q := f.liveRequest(claim, lineage.KindProjection, "owned", m, true, "ckpt-1")
	// The bytes exist only under device b. Copy a must not be able to publish them.
	f.putObject(q.Live.Object.SHA256, q.Live.Object.Size, "b", "codex:session", "history-projection")
	f.reject(q, lineage.ErrConflict)
	// The same bytes staged under a's session make the publish succeed.
	f.stage(q)
	f.apply(q)
}

func TestLivePublishRejectsWrongFenceAndCallers(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))

	stale := claim
	stale.Epoch++
	m, _ := f.projectionManifest(stale, "fenced", 1, true, lineage.LiveCursor{}, "one")
	q := f.liveRequest(claim, lineage.KindProjection, "fenced", m, true, "ckpt-1")
	f.stage(q)
	f.reject(q, lineage.ErrFenced)

	m, _ = f.projectionManifest(claim, "other-device", 1, true, lineage.LiveCursor{}, "one")
	q = f.liveRequest(claim, lineage.KindProjection, "other-device", m, true, "ckpt-1")
	f.stage(q)
	spoof := actor(f.b)
	if _, err := f.svc.Apply(context.Background(), spoof, q); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("other device published for runtime a: %v", err)
	}
	admin := lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
	if _, err := f.svc.Apply(context.Background(), admin, q); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("admin published for another device: %v", err)
	}
	if _, err := f.svc.Apply(context.Background(), actor(f.a), q); err != nil {
		t.Fatalf("owner publish: %v", err)
	}
}

func TestLivePublishOldLeaseCannotReplayUnderNewLease(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	m, _ := f.projectionManifest(claim, "p1", 1, true, lineage.LiveCursor{}, "one")
	q := f.liveRequest(claim, lineage.KindProjection, "p1", m, true, "ckpt-1")
	f.stage(q)
	f.apply(q)

	// The lease expires, and another runtime takes it.
	f.clock.Add(120)
	takeover := f.q("observer.register", f.b)
	takeover.WantLease = true
	if got := f.apply(takeover); got.State.Lease == nil || got.State.Lease.Epoch <= claim.Epoch {
		t.Fatalf("takeover did not issue a new epoch: %+v", got.State.Lease)
	}
	replay := q
	replay.RequestID = "old-lease-replay"
	f.reject(replay, lineage.ErrFenced)
	f.reject(q, lineage.ErrFenced)
}

func TestLivePublishDeltaRequiresClosureAndKeepsIndependentHead(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	base := digestOf([]byte("baseline manifest"))
	f.liveCheckpoint(claim, "ckpt-base", base)
	f.putObject(base, 17, "a", "codex:session", "checkpoint-manifest")
	headBefore := f.state().HistoryHead

	scope1 := []byte("{\"n\":1}\n")
	m1 := f.deltaManifest(claim, "d1", base, 0, int64(len(scope1)), scope1)
	q1 := f.liveRequest(claim, lineage.KindDelta, "d1", m1, true, "ckpt-base")
	f.stage(q1)
	f.putObject(digestOf(scope1), int64(len(scope1)), "a", "codex:session", "event-delta-scope")
	if r := f.apply(q1).Live; r == nil || r.Authority != lineage.AuthorityPartial || r.Recoverable || r.Canonical {
		t.Fatalf("baseline delta receipt: %+v", r)
	}

	scope2 := []byte("{\"n\":2}\n")
	m2 := f.deltaManifest(claim, "d2", base, int64(len(scope1)), int64(len(scope1)+len(scope2)), scope2)
	q2 := f.liveRequest(claim, lineage.KindDelta, "d2", m2, false, "")
	f.stage(q2)
	f.putObject(digestOf(scope2), int64(len(scope2)), "a", "codex:session", "event-delta-scope")
	f.apply(q2)

	// A dependency-only delta must find its companion object, or it is refused.
	dep := []byte("settings")
	depRef := lineage.LiveDependency{Logical: "settings.json", RawSHA256: digestOf(dep), SHA256: digestOf(dep), Size: int64(len(dep))}
	m3 := f.deltaManifest(claim, "d3", base, int64(len(scope1)+len(scope2)), int64(len(scope1)+len(scope2)), nil, depRef)
	q3 := f.liveRequest(claim, lineage.KindDelta, "d3", m3, false, "")
	f.stage(q3)
	f.putObject(digestOf(nil), 0, "a", "codex:session", "event-delta-scope")
	f.reject(q3, lineage.ErrConflict)
	f.putObject(depRef.SHA256, depRef.Size, "a", "codex:session", "event-delta-dep")
	f.apply(q3)

	if got := f.items(lineage.KindDelta); len(got.Items) != 3 || got.Items[0].Authority != lineage.AuthorityPartial {
		t.Fatalf("delta items: %+v", got)
	}
	if f.state().HistoryHead != headBefore {
		t.Fatal("delta moved canonical head")
	}
}

func TestLivePublishPagesAndSearchesWithAuthorization(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	m1, end1 := f.projectionManifest(claim, "p1", 1, true, lineage.LiveCursor{}, "alpha", "Beta")
	q1 := f.liveRequest(claim, lineage.KindProjection, "p1", m1, true, "ckpt-1")
	f.stage(q1)
	f.apply(q1)
	m2, _ := f.projectionManifest(claim, "p2", 1, false, end1, "three % literal")
	q2 := f.liveRequest(claim, lineage.KindProjection, "p2", m2, false, "")
	f.stage(q2)
	f.apply(q2)

	ctx := context.Background()
	first, err := f.svc.LiveItems(ctx, actor(f.a), "x0", lineage.KindProjection, 0, 2)
	if err != nil || len(first.Items) != 2 || !first.HasMore || first.Items[0].Seq >= first.Items[1].Seq {
		t.Fatalf("first page: %+v %v", first, err)
	}
	second, err := f.svc.LiveItems(ctx, actor(f.a), "x0", lineage.KindProjection, first.Next, 2)
	if err != nil || len(second.Items) != 1 || second.HasMore || second.Items[0].Projection.Messages[0].Text != "three % literal" {
		t.Fatalf("second page: %+v %v", second, err)
	}

	hits, err := f.svc.LiveSearch(ctx, actor(f.a), "x0", "BETA", 10)
	if err != nil || hits.Authority != lineage.AuthorityHistoryOnly || len(hits.Hits) != 1 || hits.Hits[0].Authority != lineage.AuthorityHistoryOnly {
		t.Fatalf("search: %+v %v", hits, err)
	}
	if literal, _ := f.svc.LiveSearch(ctx, actor(f.a), "x0", "%", 10); len(literal.Hits) != 1 {
		t.Fatalf("percent treated as a pattern: %+v", literal)
	}
	if _, err := f.svc.LiveSearch(ctx, actor(f.a), "x0", "", 10); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("empty query: %v", err)
	}

	other := lineage.Caller{Principal: "device:x", DeviceID: "x", Repos: []string{"git:host/other"}}
	if _, err := f.svc.LiveItems(ctx, other, "x0", lineage.KindProjection, 0, 10); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("cross-repo page read: %v", err)
	}
	if _, err := f.svc.LiveSearch(ctx, other, "x0", "beta", 10); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("cross-repo search: %v", err)
	}
	if _, err := f.svc.LiveItems(ctx, actor(f.a), "x0", "canonical", 0, 10); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("unknown kind accepted: %v", err)
	}
}

// The conversation view opens on the newest records and pages backwards, so a
// long session never needs one forward page per record before showing the tail.
func TestConversationReadsNewestWindowAndPagesBackwards(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-1", digestOf([]byte("checkpoint")))
	cursor := lineage.LiveCursor{}
	for i, batch := range []struct {
		id   string
		text string
	}{{"p1", "第一"}, {"p2", "第二"}, {"p3", "第三"}} {
		first := i == 0
		checkpoint := ""
		if first {
			checkpoint = "ckpt-1"
		}
		manifest, end := f.projectionManifest(claim, batch.id, 1, first, cursor, batch.text)
		cursor = end
		q := f.liveRequest(claim, lineage.KindProjection, batch.id, manifest, first, checkpoint)
		f.stage(q)
		f.apply(q)
	}

	ctx := context.Background()
	tail, err := f.svc.Conversation(ctx, actor(f.a), "x0", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail.Items) != 2 || !tail.HasEarlier {
		t.Fatalf("tail window: %+v", tail)
	}
	if got := tail.Items[len(tail.Items)-1].Projection.Messages[0].Text; got != "第三" {
		t.Fatalf("newest item = %q, want the last record", got)
	}
	if tail.NewestSeq <= tail.OldestSeq || tail.OldestSeq == 0 {
		t.Fatalf("cursors = oldest %d newest %d", tail.OldestSeq, tail.NewestSeq)
	}

	earlier, err := f.svc.Conversation(ctx, actor(f.a), "x0", tail.OldestSeq, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(earlier.Items) != 1 || earlier.HasEarlier || earlier.Items[0].Projection.Messages[0].Text != "第一" {
		t.Fatalf("earlier window: %+v", earlier)
	}

	if _, err := f.svc.Conversation(ctx, actor(f.a), "x0", -1, 2); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("negative cursor: %v", err)
	}
	if _, err := f.svc.Conversation(ctx, actor(f.a), "x0", 0, 0); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("zero limit: %v", err)
	}
	other := lineage.Caller{Principal: "device:x", DeviceID: "x", Repos: []string{"git:host/other"}}
	if _, err := f.svc.Conversation(ctx, other, "x0", 0, 10); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("cross-repo conversation: %v", err)
	}
}
