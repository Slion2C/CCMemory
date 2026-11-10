package runnerengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// Each case starts from a valid saved task in one state, tampers one field, and checks
// that the task fails closed: it counts as backlog, it is not rewritten, nothing is sent
// and no ledger is written.

type baselineBase int

const (
	baseFrozen baselineBase = iota
	basePut
	baseConfirmed
)

var errBaselineCrashBeforeSave = errors.New("crash before ledger save")

type taskEdit func(task *baselineTask, live *LiveSync)

type tamperCase struct {
	name string
	base baselineBase
	edit taskEdit
}

// baselineBaseTask builds a valid task in the requested state and returns the fixture,
// the fake Hub and the worker that owns the task.
func baselineBaseTask(t *testing.T, base baselineBase) (persistFixture, *baselineHub, *LiveSync) {
	t.Helper()
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	switch base {
	case baseFrozen:
		store := &baselineStore{t: t, inner: newRecordingStore(), fail: func(string) error { return errBaselineNetwork }}
		live := baselineLive(t, f, hub, store, new(int))
		baselineFlush(t, live, f)
		_ = live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
		if got := mustBaselineTask(t, live, f).State; got != baselineFrozen {
			t.Fatalf("base state %s, want frozen", got)
		}
		return f, hub, live
	case basePut:
		hub.loseBeforeStore = 1
		live := baselineLive(t, f, hub, newRecordingStore(), new(int))
		baselineFlush(t, live, f)
		_ = live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
		if got := mustBaselineTask(t, live, f).State; got != baselinePutFrozen {
			t.Fatalf("base state %s, want put-frozen", got)
		}
		return f, hub, live
	default:
		baselineHook = func(stage string) error {
			if stage == "ledger-before-save" {
				return errBaselineCrashBeforeSave
			}
			return nil
		}
		t.Cleanup(func() { baselineHook = nil })
		live := baselineLive(t, f, hub, newRecordingStore(), new(int))
		baselineFlush(t, live, f)
		if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineCrashBeforeSave) {
			t.Fatalf("base must stop before the ledger save: %v", err)
		}
		if got := mustBaselineTask(t, live, f).State; got != baselineConfirmed {
			t.Fatalf("base state %s, want confirmed", got)
		}
		return f, hub, live
	}
}

// editPut edits the saved request and re-encodes it, so the bytes stay canonical and
// only the semantic check can reject them.
func editPut(t *testing.T, edit func(q *lineage.Request)) taskEdit {
	return func(task *baselineTask, _ *LiveSync) {
		q, err := decodeBaselinePut(task.Put)
		if err != nil {
			t.Fatal(err)
		}
		edit(&q)
		raw, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		task.Put = raw
	}
}

func baselineTamperCases(t *testing.T) []tamperCase {
	return []tamperCase{
		// Frozen candidate: authority, descriptors and identity.
		{"claim-lease", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.Checkpoint.Claim.LeaseID = "forged" }},
		{"copy-claim", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.Copy.ID = "forged-copy" }},
		{"copy-lineage", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.Copy.LineageID = "other-lineage" }},
		{"fence-lease", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.Fence.LeaseID = "forged" }},
		{"fence-epoch", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.Fence.ClaimEpoch = 99 }},
		{"expected-ledger", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.ExpectedLedger = "not-a-fingerprint" }},
		{"version", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.Version = 99 }},
		{"native-cut-hash", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.Checkpoint.NativeCut.Hash = "bad" }},
		{"code-binding-without-objects", baseFrozen, func(task *baselineTask, _ *LiveSync) {
			task.Checkpoint.Code = &lineage.CodeBinding{ManifestSHA256: strings.Repeat("c", 64), BundleSHA256: strings.Repeat("d", 64), CheckpointID: task.Checkpoint.ID}
		}},
		{"native-object-substituted", baseFrozen, func(task *baselineTask, live *LiveSync) {
			digest := strings.Repeat("9", 64)
			task.Objects[0].SHA256 = digest
			task.Objects[0].Path = live.objectPath(digest)
		}},
		{"native-object-path", baseFrozen, func(task *baselineTask, _ *LiveSync) { task.Objects[0].Path = "elsewhere" }},
		{"manifest-not-last", baseFrozen, func(task *baselineTask, _ *LiveSync) {
			last := len(task.Objects) - 1
			task.Objects[0], task.Objects[last] = task.Objects[last], task.Objects[0]
		}},
		{"manifest-digest", baseFrozen, func(task *baselineTask, live *LiveSync) {
			last := len(task.Objects) - 1
			task.Objects[last].SHA256 = strings.Repeat("e", 64)
			task.Objects[last].Path = live.objectPath(task.Objects[last].SHA256)
		}},
		{"stored-before-confirm", baseFrozen, func(task *baselineTask, _ *LiveSync) {
			cp := task.Checkpoint
			task.Stored = &cp
		}},
		{"ledger-before-confirm", baseFrozen, func(task *baselineTask, _ *LiveSync) {
			task.Ledger = &livesync.Ledger{SourceKey: task.LineageID}
		}},
		{"put-before-acks", baseFrozen, func(task *baselineTask, _ *LiveSync) {
			q := lineage.Request{Version: lineage.Version, Action: "checkpoint.put", RequestID: "r", LineageID: task.LineageID,
				Runtime: task.Claim.Runtime, Copy: task.Copy, Claim: task.Claim, Checkpoint: &task.Checkpoint}
			raw, err := json.Marshal(q)
			if err != nil {
				panic(err)
			}
			task.Put, task.State = raw, baselinePutFrozen
		}},

		// Saved checkpoint.put: it must describe exactly this task.
		{"put-version", basePut, editPut(t, func(q *lineage.Request) { q.Version = 2 })},
		{"put-action", basePut, editPut(t, func(q *lineage.Request) { q.Action = "history.batch" })},
		{"put-request-id", basePut, editPut(t, func(q *lineage.Request) { q.RequestID = "" })},
		{"put-claim", basePut, editPut(t, func(q *lineage.Request) { q.Claim.Epoch = 7 })},
		{"put-runtime", basePut, editPut(t, func(q *lineage.Request) { q.Runtime.ID = "forged-runtime" })},
		{"put-copy", basePut, editPut(t, func(q *lineage.Request) { q.Copy.ID = "forged-copy" })},
		{"put-lineage", basePut, editPut(t, func(q *lineage.Request) { q.LineageID = "other" })},
		{"put-checkpoint", basePut, editPut(t, func(q *lineage.Request) { q.Checkpoint.Manifest = strings.Repeat("e", 64) })},
		{"put-missing", basePut, func(task *baselineTask, _ *LiveSync) { task.Put = nil }},

		// Confirmed: the stored package and the cursor must both match the candidate.
		{"stored-content", baseConfirmed, func(task *baselineTask, _ *LiveSync) { task.Stored.Manifest = strings.Repeat("e", 64) }},
		{"stored-archived", baseConfirmed, func(task *baselineTask, _ *LiveSync) { task.Stored.Archived = true }},
		{"ledger-source", baseConfirmed, func(task *baselineTask, _ *LiveSync) { task.Ledger.SourceKey = "other" }},
		{"ledger-checkpoint", baseConfirmed, func(task *baselineTask, _ *LiveSync) { task.Ledger.Baseline.CheckpointID = "forged" }},
		{"ledger-manifest", baseConfirmed, func(task *baselineTask, _ *LiveSync) {
			task.Ledger.Baseline.ManifestSHA256 = strings.Repeat("e", 64)
		}},
		{"ledger-offset", baseConfirmed, func(task *baselineTask, _ *LiveSync) { task.Ledger.Offset++ }},
		{"ledger-missing", baseConfirmed, func(task *baselineTask, _ *LiveSync) { task.Ledger = nil }},
		{"confirmed-without-put", baseConfirmed, func(task *baselineTask, _ *LiveSync) { task.Put = nil }},
	}
}

func TestBaselineTamperedTasksFailClosed(t *testing.T) {
	for _, c := range baselineTamperCases(t) {
		c := c
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f, hub, live := baselineBaseTask(t, c.base)
			id := f.hub.state.ID
			if _, ok, err := live.loadBaselineTask(id); err != nil || !ok {
				t.Fatalf("the base task must validate before tampering: ok=%v err=%v", ok, err)
			}
			path := live.baselineTaskPath(id)
			task := mustBaselineTask(t, live, f)
			c.edit(&task, live)
			mutated, err := json.Marshal(task)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, mutated, 0o600); err != nil {
				t.Fatal(err)
			}
			if !live.pendingBaselineTask(id) {
				t.Fatal("a tampered task must still count as backlog")
			}
			if _, _, err := live.loadBaselineTask(id); err == nil {
				t.Fatal("a tampered task must fail validation")
			}
			puts := len(hub.puts)
			if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err == nil {
				t.Fatal("a tampered task must not resume")
			}
			if got, _ := os.ReadFile(path); !bytes.Equal(got, mutated) {
				t.Fatal("a tampered task must not be rewritten")
			}
			if len(hub.puts) != puts {
				t.Fatalf("a tampered task sent %d put(s)", len(hub.puts)-puts)
			}
			if baselineHasLedger(t, live, f) {
				t.Fatal("a tampered task must not write a ledger")
			}
		})
	}
}
