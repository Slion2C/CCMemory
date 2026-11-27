package lineage

import "sort"

// compactReceiptActions names the high-frequency content actions whose receipt
// is reduced to a bounded ReceiptSummary. They commit on every canonical or
// live batch, and storing the complete Result.State with each one duplicates the
// lineage row and makes protocol_receipts grow with the transcript itself.
//
// Every other action keeps the historical full receipt: lifecycle, runtime,
// recovery and checkpoint answers are comparatively rare and clients replay the
// exact first snapshot. A nil summary therefore always means the old format.
func compactReceiptAction(action string) bool {
	switch action {
	case "history.batch", "live.publish":
		return true
	}
	return false
}

// SummaryReceiptAction reports whether an operation's receipt is stored as the
// bounded summary form. The storage adapter uses it to scope the offline
// retention-window prune to the receipts that can be rebuilt from the lineage.
func SummaryReceiptAction(action string) bool {
	return compactReceiptAction(action)
}

// storedReceipt builds the row a write path persists. For a compact action the
// full state snapshot is replaced by its identity, the first committed canonical
// head and the small result fields. A retry rebuilds the state snapshot from the
// current committed lineage row in the replaying transaction.
func storedReceipt(action, hash string, version int, result Result) Receipt {
	if !compactReceiptAction(action) {
		return Receipt{Hash: hash, Result: result}
	}
	summary := ReceiptSummary{Version: version, Result: result}
	summary.Result.State = nil
	if result.State != nil {
		summary.StateID = result.State.ID
		summary.Head = result.State.HistoryHead
	}
	return Receipt{Hash: hash, Summary: &summary}
}

// replayReceiptResult answers a repeated request from its stored receipt. A full
// receipt replays its first snapshot unchanged. A summarized receipt rebuilds the
// same snapshot from the state the replay transaction just loaded, restoring the
// head the first commit answered with.
func replayReceiptResult(r Receipt, state State) Result {
	return r.summaryResult(state)
}

// maxIssuedClaims bounds the claim history carried in one lineage row. Every
// lease grant appends to IssuedClaims forever, so a long-running session would
// keep the old claims in the JSON blob although only the active claim and the
// recent final-checkpoint windows can still be referenced.
//
// A final checkpoint is accepted only while its claim is still listed. Keeping
// the most recent grants is enough for late final packages: an executor that
// uploaded a checkpoint after hundreds of later grants is treated as fenced,
// which is already the protocol's answer for an over-age claim.
const maxIssuedClaims = 64

// pruneIssuedClaims keeps the active lease claim and the newest grants. It runs
// after a grant decision so the bound is enforced by the domain, not by a
// background sweeper that could race a checkpoint write.
func pruneIssuedClaims(state *State) {
	if len(state.IssuedClaims) <= maxIssuedClaims {
		return
	}
	keep := make(map[string]bool, maxIssuedClaims+1)
	if state.Lease != nil {
		keep[state.Lease.LeaseID] = true
	}
	ids := make([]string, 0, len(state.IssuedClaims))
	for id := range state.IssuedClaims {
		ids = append(ids, id)
	}
	// Newest epoch first, then the ID as a deterministic tie-break, so pruning is
	// stable across identical states and tests do not depend on map order.
	sort.Slice(ids, func(i, j int) bool {
		a, b := state.IssuedClaims[ids[i]], state.IssuedClaims[ids[j]]
		if a.Epoch != b.Epoch {
			return a.Epoch > b.Epoch
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		if len(keep) >= maxIssuedClaims {
			break
		}
		keep[id] = true
	}
	for id := range state.IssuedClaims {
		if !keep[id] {
			delete(state.IssuedClaims, id)
		}
	}
}
