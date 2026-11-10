package livesync

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func versionedDependencyTask(t *testing.T) (TaskStore, Ledger, string, DeltaTask) {
	t.Helper()
	ctx := context.Background()
	ts := TaskStore{Dir: t.TempDir()}
	native := writeNative(t, "{\"native\":1}\n")
	ledger := ledgerAt(t, native, 0)
	var refs []DependencyRef
	var objects []DependencyObject
	for _, value := range []string{"first frozen dependency", "second frozen dependency"} {
		data := []byte(value)
		ref := DependencyRef{Logical: value + ".txt", RawSHA256: sha256Hex(data), SHA256: sha256Hex(data), Size: int64(len(data))}
		object, err := StageDeltaDependency(ctx, ts.Dir, ref, data)
		if err != nil {
			t.Fatal(err)
		}
		refs, objects = append(refs, ref), append(objects, object)
	}
	runtime := lineage.Runtime{DeviceID: "device", ID: "runtime", Generation: 1}
	claim := lineage.Claim{LeaseID: "lease", Epoch: 1, Runtime: runtime, CopyID: "copy"}
	head := lineage.EmptyHead()
	fence := Fence{LeaseID: claim.LeaseID, ClaimEpoch: claim.Epoch, RuntimeGeneration: runtime.Generation, HeadHash: head.Hash}
	manifest, err := NewDeltaManifestWithUpdates(ledger, DeltaDecision{Kind: DecisionNone, From: 0, To: 0}, nil, refs, fence, ledger.SourceKey, claim.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	task, err := NewDeltaTask(ts.Dir, ledger.SourceKey, manifest, nil)
	if err != nil {
		t.Fatal(err)
	}
	bytes, _ := json.Marshal(manifest)
	task.LocalVersion, task.DependencyObjects = DeltaTaskVersion, objects
	task.Publish = &lineage.Request{Version: lineage.Version, Action: "live.publish", RequestID: "fixed-request", LineageID: ledger.SourceKey, Runtime: runtime, Copy: lineage.Copy{ID: claim.CopyID}, Claim: claim, ExpectedHead: head,
		Live: lineage.NewLivePublish(lineage.KindDelta, manifest.BatchID, bytes, false, "")}
	if err := ts.Save(task); err != nil {
		t.Fatal(err)
	}
	return ts, ledger, native, task
}

type dependencyAckStore struct {
	calls  map[string]int
	fail   string
	failed bool
}

var errDependencyWindow = errors.New("dependency budget window exhausted")

func (s *dependencyAckStore) PutFile(_ context.Context, kind, path string) (string, error) {
	digest, err := FileDigest(path)
	if err != nil {
		return "", err
	}
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[kind+":"+digest]++
	if kind == DependencyKind && digest == s.fail && !s.failed {
		s.failed = true
		return "", errDependencyWindow
	}
	return digest, nil
}

func TestDeltaDependenciesDurableAckResumesWithoutPrefixInit(t *testing.T) {
	ts, ledger, native, task := versionedDependencyTask(t)
	requestBefore, _ := json.Marshal(task.Publish)
	store := &dependencyAckStore{fail: task.DependencyObjects[1].SHA256}
	ctx := context.Background()
	if _, err := ExecuteDelta(ctx, store, okFence, ts, task); !errors.Is(err, errDependencyWindow) {
		t.Fatalf("second dependency must pause: %v", err)
	}
	pending, err := ts.Load()
	if err != nil || len(pending) != 1 {
		t.Fatalf("task lost: %v", err)
	}
	task = pending[0]
	if task.State != StatePlanned || !task.DependencyObjects[0].Uploaded || task.DependencyObjects[1].Uploaded {
		t.Fatalf("dependency ACK must be durable independently: %+v", task.DependencyObjects)
	}
	if len(ledger.Baseline.Dependencies) != 0 {
		t.Fatal("dependency upload must not advance the ledger")
	}
	// A new executor reads the saved state, never reconstructs native companions.
	task, err = ExecuteDelta(ctx, store, okFence, ts, task)
	if err != nil || task.State != StateManifestUploaded {
		t.Fatalf("resume = %s %v", task.State, err)
	}
	if store.calls[DependencyKind+":"+task.DependencyObjects[0].SHA256] != 1 || store.calls[DependencyKind+":"+task.DependencyObjects[1].SHA256] != 2 {
		t.Fatalf("previously ACKed dependency was sent again: %v", store.calls)
	}
	requestAfter, _ := json.Marshal(task.Publish)
	if string(requestBefore) != string(requestAfter) {
		t.Fatal("resuming dependency progress changed the publish request")
	}
	task, err = PublishDelta(ctx, func(context.Context, lineage.Request) error { return nil }, ts, task)
	if err != nil {
		t.Fatal(err)
	}
	ls := LedgerStore{Dir: t.TempDir()}
	next, err := CommitDelta(ts, ls, ledger.SourceKey, ledger, task, native)
	if err != nil || next.Offset != ledger.Offset || len(next.Baseline.Dependencies) != 2 {
		t.Fatalf("receipt must commit only dependency closure: %+v %v", next, err)
	}
	for _, object := range task.DependencyObjects {
		if _, err := os.Stat(object.Path); err != nil {
			t.Fatal("shared dependency content must not be removed with a task")
		}
	}
}

func TestDeltaVersionedDependencyValidationFailsClosed(t *testing.T) {
	for _, mutation := range []string{"missing-metadata", "wrong-digest", "outside-path", "unknown-version", "legacy-with-objects", "published-without-dependency-ack"} {
		t.Run(mutation, func(t *testing.T) {
			ts, ledger, native, task := versionedDependencyTask(t)
			switch mutation {
			case "missing-metadata":
				task.DependencyObjects = nil
			case "wrong-digest":
				task.DependencyObjects[0].SHA256 = task.DependencyObjects[1].SHA256
			case "outside-path":
				task.DependencyObjects[0].Path = filepath.Join(t.TempDir(), "outside")
			case "unknown-version":
				task.LocalVersion = 2
			case "legacy-with-objects":
				task.LocalVersion = 0
			case "published-without-dependency-ack":
				task.State = StatePublished
			}
			store := &dependencyAckStore{}
			if _, err := ExecuteDelta(context.Background(), store, okFence, ts, task); !errors.Is(err, ErrDeltaDependency) {
				t.Fatalf("invalid task accepted: %v", err)
			}
			called := false
			if _, err := PublishDelta(context.Background(), func(context.Context, lineage.Request) error { called = true; return nil }, ts, task); !errors.Is(err, ErrDeltaDependency) || called {
				t.Fatalf("invalid task published: %v", err)
			}
			if _, err := CommitDelta(ts, LedgerStore{Dir: t.TempDir()}, ledger.SourceKey, ledger, task, native); !errors.Is(err, ErrDeltaDependency) {
				t.Fatalf("invalid task committed: %v", err)
			}
			if len(store.calls) != 0 {
				t.Fatal("invalid dependency metadata reached CAS")
			}
		})
	}
}

func TestDeltaUnacknowledgedStagedDependencyCorruptionIsNotRepaired(t *testing.T) {
	ts, _, _, task := versionedDependencyTask(t)
	object := task.DependencyObjects[0]
	if err := os.WriteFile(object.Path, []byte("different bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := &dependencyAckStore{}
	if _, err := ExecuteDelta(context.Background(), store, okFence, ts, task); err == nil || len(store.calls) != 0 {
		t.Fatalf("corrupt frozen dependency was uploaded: %v", err)
	}
	ref := task.Manifest.DependencyUpdates[0]
	if _, err := StageDeltaDependency(context.Background(), ts.Dir, ref, []byte("first frozen dependency")); err == nil {
		t.Fatal("staging must not overwrite corrupted content still referenced by pending work")
	}
	if bytes, _ := os.ReadFile(object.Path); string(bytes) != "different bytes" {
		t.Fatal("corrupt frozen content was silently replaced")
	}
}

func TestDeltaLegacyTaskRetainsOriginalDependencyContract(t *testing.T) {
	ts, _, _, task := versionedDependencyTask(t)
	task.LocalVersion, task.DependencyObjects = 0, nil
	before, _ := json.Marshal(task.Publish)
	if err := ts.Save(task); err != nil {
		t.Fatal(err)
	}
	store := &dependencyAckStore{}
	next, err := ExecuteDelta(context.Background(), store, okFence, ts, task)
	if err != nil {
		t.Fatal(err)
	}
	for key := range store.calls {
		if len(key) >= len(DependencyKind)+1 && key[:len(DependencyKind)+1] == DependencyKind+":" {
			t.Fatal("legacy task must not invent dependency upload metadata")
		}
	}
	stored, err := ts.Load()
	if err != nil || len(stored) != 1 || stored[0].LocalVersion != 0 || len(stored[0].DependencyObjects) != 0 {
		t.Fatalf("legacy local schema was upgraded: %v", err)
	}
	after, _ := json.Marshal(next.Publish)
	if string(before) != string(after) {
		t.Fatal("legacy publish bytes changed")
	}
}
