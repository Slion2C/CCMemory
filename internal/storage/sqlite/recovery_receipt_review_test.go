package sqlite

import (
	"context"
	"reflect"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

func assertReceiptNotReady(t *testing.T, result lineage.Result) {
	t.Helper()
	if result.State == nil || result.State.Recoverable || result.State.RecoverableCheckpoint != "" {
		t.Fatalf("receipt advertises stale READY: %+v", result.State)
	}
}

func TestRecoveryReceiptHistoryAdvance(t *testing.T) {
	g := newGateWorld(t)
	g.f.store.SetRecoveryVerificationEnabled(true)
	if !g.f.state().Recoverable {
		t.Fatal("fixture lacks accepted READY proof")
	}
	observe := g.f.q("observer.register", g.f.a)
	observe.WantLease, observe.Base, observe.LocalHead = true, g.head, g.head
	claim := g.f.apply(observe).State.Lease.Claim
	old := g.f.q("observer.heartbeat", g.f.a)
	old.Claim = claim
	ready := g.f.apply(old)
	if !ready.State.Recoverable {
		t.Fatal("fixture receipt is not READY")
	}
	q := g.f.batch(claim, g.head, "{\"next\":1}\n")
	first := g.f.apply(q)
	assertReceiptNotReady(t, first)
	if first.State.Recovery[g.cp.ID].EffectiveRecoverability != "verified" {
		t.Fatal("history advance discarded the valid historical checkpoint proof")
	}
	if err := g.f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		for _, key := range []struct{ principal, id string }{{actor(q.Runtime).Principal, q.RequestID}, {"x0:" + claim.LeaseID, q.BatchID}} {
			r, err := tx.Receipt(key.principal, "history.batch", key.id)
			if err != nil {
				return err
			}
			if r.Summary != nil {
				// A bounded history receipt carries no state snapshot at all, so it
				// cannot advertise READY; replay rebuilds the state from the row.
				if r.Summary.Result.State != nil || r.Result.State != nil {
					t.Fatalf("summary receipt embeds a state snapshot: %+v", r)
				}
				continue
			}
			assertReceiptNotReady(t, r.Result)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if first.State.HistoryHead != q.ResultingHead {
		t.Fatal("append lost resulting head")
	}
	replay := g.f.apply(q)
	assertReceiptNotReady(t, replay)
	if !reflect.DeepEqual(first.Event, replay.Event) || replay.State.HistoryHead != first.State.HistoryHead {
		t.Fatal("replay changed accepted operation")
	}
	q.RequestID = "changed-request-id"
	assertReceiptNotReady(t, g.f.apply(q))
	// Older ACK snapshots must not advertise coverage of the current, later history.
	stale := g.f.apply(old)
	assertReceiptNotReady(t, stale)
	if stale.State.HistoryHead != ready.State.HistoryHead {
		t.Fatal("replay rewrote historical ACK head")
	}
	g.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryAcceptance(g.acc.ID, recoveryT0.Add(20*time.Minute), "withdrawn")
	})
	for _, id := range []string{q.RequestID, "another-request-id"} {
		q.RequestID = id
		replayed := g.f.apply(q)
		assertReceiptNotReady(t, replayed)
		if replayed.State.Recovery[g.cp.ID].EffectiveRecoverability != "partial" {
			t.Fatal("batch receipt replay kept withdrawn checkpoint proof")
		}
	}
	if g.f.state().HistoryHead != q.ResultingHead {
		t.Fatal("replay appended history again")
	}
	g.f.clock.Add(1000)
	g.f.reject(q, lineage.ErrFenced)
}

func TestRecoveryReceiptTrustWithdrawal(t *testing.T) {
	for _, mode := range []string{"acceptance", "key", "profile", "disabled", "archived", "changed-cut"} {
		t.Run(mode, func(t *testing.T) {
			g := newGateWorld(t)
			g.f.store.SetRecoveryVerificationEnabled(true)
			q := g.f.q("observer.register", g.f.a)
			q.WantLease, q.Base, q.LocalHead = true, g.head, g.head
			original := g.f.apply(q)
			if !original.State.Recoverable || original.State.Recovery[g.cp.ID].EffectiveRecoverability != "verified" {
				t.Fatal("fixture lacks accepted receipt proof")
			}
			var rawReceipt string
			if err := g.f.store.read.QueryRow(`SELECT receipt_json FROM protocol_receipts WHERE principal=? AND operation=? AND request_id=?`, actor(q.Runtime).Principal, q.Action, q.RequestID).Scan(&rawReceipt); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "acceptance":
				g.must(func(tx lineage.RecoveryTransaction) error {
					return tx.RevokeRecoveryAcceptance(g.acc.ID, recoveryT0.Add(20*time.Minute), "withdrawn")
				})
			case "key":
				g.must(func(tx lineage.RecoveryTransaction) error {
					return tx.RevokeRecoveryTrustKey(g.acc.KeyID, recoveryT0.Add(20*time.Minute), "withdrawn")
				})
			case "profile":
				g.must(func(tx lineage.RecoveryTransaction) error {
					return tx.RevokeRecoveryProfile(g.acc.ProfileID, g.acc.ProfileVersion, recoveryT0.Add(20*time.Minute), "withdrawn")
				})
			case "disabled":
				g.f.store.SetRecoveryVerificationEnabled(false)
			case "archived":
				cp := g.cp
				cp.Archived = true
				g.putCheckpoint(cp)
			case "changed-cut":
				cp := g.cp
				cp.NativeCut.AdapterVersion = "changed-adapter"
				g.putCheckpoint(cp)
			}
			result := g.f.apply(q)
			assertReceiptNotReady(t, result)
			if result.State.Recovery[g.cp.ID].EffectiveRecoverability != "partial" || result.State.CanRecover(g.cp) {
				t.Fatalf("replay retained withdrawn verification: %+v", result.State.Recovery)
			}
			if !reflect.DeepEqual(original.State.Lease, result.State.Lease) {
				t.Fatal("proof refresh changed lease receipt")
			}
			var after string
			if err := g.f.store.read.QueryRow(`SELECT receipt_json FROM protocol_receipts WHERE principal=? AND operation=? AND request_id=?`, actor(q.Runtime).Principal, q.Action, q.RequestID).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after != rawReceipt {
				t.Fatal("replay rewrote immutable receipt")
			}
			// Runtime authorization still precedes receipt replay.
			err := g.f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error { rt := g.f.a; rt.Generation++; return tx.PutRuntime(rt) })
			if err != nil {
				t.Fatal(err)
			}
			g.f.reject(q, lineage.ErrFenced)
		})
	}
}

func TestRecoveryReceiptAttemptHintsStayCurrent(t *testing.T) {
	for _, mode := range []string{"unchanged", "history", "archived", "changed-cut", "changed-objects", "changed-code", "deleted"} {
		t.Run(mode, func(t *testing.T) {
			g := newGateWorld(t)
			g.f.store.SetRecoveryVerificationEnabled(true)
			q := g.f.q("observer.register", g.f.a)
			q.WantLease, q.Base, q.LocalHead = true, g.head, g.head
			original := g.f.apply(q)
			if !original.State.Restorable || original.State.RestorableCheckpoint != g.cp.ID {
				t.Fatal("fixture lacks attempt-ready receipt")
			}
			switch mode {
			case "history":
				batch := g.f.batch(original.State.Lease.Claim, g.head, "{\"later\":1}\n")
				g.f.apply(batch)
			case "archived":
				cp := g.cp
				cp.Archived = true
				g.putCheckpoint(cp)
			case "changed-cut":
				cp := g.cp
				cp.NativeCut.AdapterVersion = "changed"
				g.putCheckpoint(cp)
			case "changed-objects":
				cp := g.cp
				cp.Objects = []string{digestOf([]byte("other object"))}
				g.putCheckpoint(cp)
			case "changed-code":
				cp := g.cp
				code := *cp.Code
				code.TreeSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
				cp.Code = &code
				g.putCheckpoint(cp)
			case "deleted":
				if err := g.f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
					state, err := tx.State("x0")
					if err != nil {
						return err
					}
					delete(state.Checkpoints, g.cp.ID)
					return tx.PutState(state)
				}); err != nil {
					t.Fatal(err)
				}
			}
			// Turning off verification must not prevent attempts at an unchanged
			// snapshot, and it must never let serialized receipt hints grant proof.
			g.f.store.SetRecoveryVerificationEnabled(false)
			result := g.f.apply(q)
			if mode == "unchanged" {
				if !result.State.Restorable || result.State.RestorableCheckpoint != g.cp.ID {
					t.Fatal("disabled proof resolver blocked a valid attempt hint")
				}
			} else if result.State.Restorable || result.State.RestorableCheckpoint != "" {
				t.Fatalf("replay advertised stale attempt: %v/%q", result.State.Restorable, result.State.RestorableCheckpoint)
			}
			assertReceiptNotReady(t, result)
			if result.State.CanRecover(g.cp) || result.State.Recovery[g.cp.ID].EffectiveRecoverability == "verified" {
				t.Fatal("receipt reconstructed withdrawn authority")
			}
			if result.State.HistoryHead != original.State.HistoryHead || !reflect.DeepEqual(result.Event, original.Event) || !reflect.DeepEqual(result.State.Checkpoints, original.State.Checkpoints) {
				t.Fatal("hint refresh rewrote historical snapshot")
			}
		})
	}
}
