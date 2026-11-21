package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// insertLegacyReceipts writes receipts straight into the table, bypassing the
// bounded writer, exactly as an older build left them behind.
func insertLegacyReceipts(t *testing.T, s *Store, principal, action string, n int, payload int) {
	t.Helper()
	body := `{"hash":"legacy","result":{"state":{"padding":"` + strings.Repeat("x", payload) + `"}}}`
	for i := 0; i < n; i++ {
		if _, err := s.write.ExecContext(context.Background(),
			`INSERT INTO protocol_receipts(principal,operation,request_id,receipt_json) VALUES(?,?,?,?)`,
			principal, action, fmt.Sprintf("%s-%04d", action, i), body); err != nil {
			t.Fatal(err)
		}
	}
}

func countReceipts(t *testing.T, s *Store, principal, action string) int {
	t.Helper()
	var n int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM protocol_receipts WHERE principal=? AND operation=?`, principal, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func receiptExists(t *testing.T, s *Store, principal, action, id string) bool {
	t.Helper()
	var n int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM protocol_receipts WHERE principal=? AND operation=? AND request_id=?`, principal, action, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// A lease renewal is replay-safe, so its receipts are bounded. Every canonical or
// lifecycle receipt stays immutable forever.
func TestTransientHeartbeatReceiptsStayBounded(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	batch := f.batch(claim, lineage.EmptyHead(), "{\"role\":\"user\"}\n")
	f.apply(batch)

	var last lineage.Request
	for i := 0; i < 100; i++ {
		beat := f.q("observer.heartbeat", f.a)
		beat.Claim = claim
		last = beat
		f.apply(beat)
	}
	if n := countReceipts(t, f.store, "device:a", "observer.heartbeat"); n != maxEphemeralReceipts {
		t.Fatalf("heartbeat receipts = %d, want %d", n, maxEphemeralReceipts)
	}
	// The newest receipts still replay their exact accepted result.
	if !receiptExists(t, f.store, "device:a", "observer.heartbeat", last.RequestID) {
		t.Fatal("the newest heartbeat receipt was pruned")
	}
	// The pruned oldest request re-applies instead of conflicting: a renewal only
	// extends an authority the caller still owns.
	old := f.q("observer.heartbeat", f.a)
	old.Claim = claim
	if _, err := f.svc.Apply(context.Background(), actor(f.a), old); err != nil {
		t.Fatalf("replaying a pruned heartbeat failed: %v", err)
	}
	// Non-renewal receipts are never touched.
	if !receiptExists(t, f.store, "device:a", "history.batch", batch.RequestID) {
		t.Fatal("a canonical batch receipt was pruned")
	}
	var registrations int
	if err := f.store.read.QueryRow(`SELECT COUNT(*) FROM protocol_receipts WHERE principal=? AND operation=?`, "device:a", "observer.register").Scan(&registrations); err != nil {
		t.Fatal(err)
	}
	if registrations == 0 {
		t.Fatal("observation registration receipts were pruned")
	}
}

// An upgraded database carries every heartbeat receipt its Runners ever sent.
// Opening it must bound them before serving.
func TestOpenPrunesLegacyTransientReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	insertLegacyReceipts(t, s, "device:old", "observer.heartbeat", 200, 32)
	insertLegacyReceipts(t, s, "device:old", "init.heartbeat", 50, 32)
	if _, err := s.write.ExecContext(context.Background(),
		`INSERT INTO protocol_receipts(principal,operation,request_id,receipt_json) VALUES(?,?,?,?)`,
		"device:old", "history.batch", "old-batch", `{"hash":"h"}`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if n := countReceipts(t, reopened, "device:old", "observer.heartbeat"); n != maxEphemeralReceipts {
		t.Fatalf("observer.heartbeat receipts after reopen = %d, want %d", n, maxEphemeralReceipts)
	}
	if n := countReceipts(t, reopened, "device:old", "init.heartbeat"); n != maxEphemeralReceipts {
		t.Fatalf("init.heartbeat receipts after reopen = %d, want %d", n, maxEphemeralReceipts)
	}
	if !receiptExists(t, reopened, "device:old", "history.batch", "old-batch") {
		t.Fatal("open pruning removed a canonical receipt")
	}
}

// Compact reclaims the file space pruned rows leave behind, and keeps reads
// working afterwards.
func TestCompactReclaimsPrunedReceiptSpace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compact.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	insertLegacyReceipts(t, s, "device:old", "observer.heartbeat", 400, 16<<10)
	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("compact: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := countReceipts(t, s, "device:old", "observer.heartbeat"); n != maxEphemeralReceipts {
		t.Fatalf("heartbeat receipts after compact = %d, want %d", n, maxEphemeralReceipts)
	}
	var freelist int
	if err := s.read.QueryRow(`PRAGMA freelist_count`).Scan(&freelist); err != nil {
		t.Fatal(err)
	}
	if freelist != 0 {
		t.Fatalf("compact left %d free pages", freelist)
	}
	// 400 receipts of 16 KiB each produce a multi-megabyte file; a compacted
	// database keeps only the schema and 32 bounded rows.
	if after.Size() >= 4<<20 {
		t.Fatalf("compacted database is still %d bytes", after.Size())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func totalChanges(t *testing.T, s *Store) int64 {
	t.Helper()
	var n int64
	if err := s.write.QueryRow(`SELECT total_changes()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Polling a snapshot or the session list must not rewrite rows while nothing
// expired. Otherwise every idle tick grows the write-ahead log for no reason.
func TestIdleReadPollsDoNotRewriteRows(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	caller := actor(f.a)
	if _, err := f.svc.Snapshot(ctx, caller); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Sessions(ctx, caller); err != nil {
		t.Fatal(err)
	}
	before := totalChanges(t, f.store)
	for i := 0; i < 3; i++ {
		if _, err := f.svc.Snapshot(ctx, caller); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Sessions(ctx, caller); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Get(ctx, caller, "x0"); err != nil {
			t.Fatal(err)
		}
	}
	if after := totalChanges(t, f.store); after != before {
		t.Fatalf("idle read polls changed %d rows", after-before)
	}
}

// A transition that expires authority must still be persisted by a read path.
func TestSnapshotPollPersistsExpiredLease(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	f.observe(f.a)
	before := totalChanges(t, f.store)
	// Move the fixture's Hub clock past the lease duration; every read path
	// computes expiry with it.
	f.clock.Add(61)
	if _, err := f.svc.Snapshot(ctx, actor(f.a)); err != nil {
		t.Fatal(err)
	}
	if after := totalChanges(t, f.store); after == before {
		t.Fatal("an expired lease was not persisted")
	}
	if st := f.state(); st.Lease != nil {
		t.Fatalf("expired lease survived a poll: %+v", st.Lease)
	}
}
