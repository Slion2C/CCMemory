package livesync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A dummy token in the shape the redactor recognises. It is not a real key.
const dummyToken = "sk-DUMMYTESTTOKEN0000000000000000"

// The staged scope is sanitized, while the cursor advances over the raw bytes.
func TestStagedScopeIsSanitizedButCursorUsesRawBytes(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 8)
	line := "{\"tool\":\"exec\",\"input\":\"token " + dummyToken + "\"}\n"
	appendFile(t, path, line)

	dir := t.TempDir()
	ts := TaskStore{Dir: dir}
	ls := LedgerStore{Dir: t.TempDir()}
	_ = ls.Save(testKey, l)
	dec := PlanDelta(l, input(t, l, path))
	scope, to, err := ReadScope(context.Background(), path, dec.From, MaxScopeBytes)
	if err != nil {
		t.Fatal(err)
	}
	dec.To = to
	m, err := NewDeltaManifest(l, dec, scope, fence(1), "lineage-1", "copy-1")
	if err != nil {
		t.Fatal(err)
	}
	task, err := NewDeltaTask(dir, testKey, m, scope)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := os.ReadFile(task.ScopePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(staged), dummyToken) {
		t.Fatal("the staged scope must not contain the credential")
	}
	if string(staged) == string(scope) {
		t.Fatal("the staged scope must be the sanitized form, not the raw bytes")
	}
	if m.RawSHA256 != sha256Hex(scope) || m.RawSize != int64(len(scope)) {
		t.Fatal("the manifest must still describe the raw native range")
	}
	if !strings.Contains(string(scope), dummyToken) {
		t.Fatal("the native file itself must remain intact")
	}
	// The cursor advances from the raw bytes, which are read back from the file.
	task, err = ExecuteDelta(context.Background(), newFakeStore(), okFence, ts, task)
	if err != nil {
		t.Fatal(err)
	}
	task = publishDelta(t, ts, task)
	next, err := CommitDelta(ts, ls, testKey, l, task, path)
	if err != nil {
		t.Fatal(err)
	}
	if next.Offset != int64(len("{\"a\":1}\n")+len(line)) {
		t.Fatalf("cursor = %d", next.Offset)
	}
}

// Dependency-only deltas publish companion changes with no byte range, and the
// committed closure reflects the new digest.
func TestDependencyUpdatesCommitIntoClosure(t *testing.T) {
	path := writeNative(t, "{\"a\":1}\n")
	l := ledgerAt(t, path, 8)
	l.Baseline.Dependencies = []DependencyRef{{Logical: "tool-results/a.txt", SHA256: "old", Size: 3}}
	update := DependencyRef{Logical: "tool-results/a.txt", SHA256: "new", Size: 4}
	dec := DeltaDecision{Kind: DecisionNone, From: 8, To: 8}
	m, err := NewDeltaManifestWithUpdates(l, dec, nil, []DependencyRef{update}, fence(1), "lineage-1", "copy-1")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ts := TaskStore{Dir: dir}
	ls := LedgerStore{Dir: t.TempDir()}
	task, err := NewDeltaTask(dir, testKey, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	task.State = StateManifestUploaded
	task = publishDelta(t, ts, task)
	next, err := CommitDelta(ts, ls, testKey, l, task, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Baseline.Dependencies) != 1 || next.Baseline.Dependencies[0].SHA256 != "new" {
		t.Fatalf("closure = %+v", next.Baseline.Dependencies)
	}
	if next.Offset != 8 {
		t.Fatal("a dependency-only delta must not move the byte cursor")
	}
}

// Successive rounds over more than 8 MiB cover every byte once, with no overlap.
func TestRangesCoverLargeGrowthOnceWithoutOverlap(t *testing.T) {
	path := writeNative(t, "")
	l := ledgerAt(t, path, 0)
	ts := TaskStore{Dir: t.TempDir()}
	ls := LedgerStore{Dir: t.TempDir()}
	_ = ls.Save(testKey, l)
	chunk := strings.Repeat("x", 3<<20) + "\n" // 3 MiB+1 per append
	var covered int64
	for round := 0; round < 4; round++ {
		appendFile(t, path, chunk)
		cur, _, _ := ls.Load(testKey)
		for guard := 0; guard < 4; guard++ {
			in := input(t, cur, path)
			dec := PlanDelta(cur, in)
			if dec.Kind == DecisionNone {
				break
			}
			if dec.Kind != DecisionDelta {
				t.Fatalf("unexpected decision %s/%s", dec.Kind, dec.Reason)
			}
			scope, to, err := ReadScope(context.Background(), path, dec.From, MaxScopeBytes)
			if err != nil {
				t.Fatal(err)
			}
			dec.To = to
			if dec.From != covered {
				t.Fatalf("range starts at %d, expected %d (overlap or gap)", dec.From, covered)
			}
			m, err := NewDeltaManifest(cur, dec, scope, fence(1), "lineage-1", "copy-1")
			if err != nil {
				t.Fatal(err)
			}
			task, _ := NewDeltaTask(ts.Dir, testKey, m, scope)
			task, err = ExecuteDelta(context.Background(), newFakeStore(), okFence, ts, task)
			if err != nil {
				t.Fatal(err)
			}
			task = publishDelta(t, ts, task)
			cur, err = CommitDelta(ts, ls, testKey, cur, task, path)
			if err != nil {
				t.Fatal(err)
			}
			covered = cur.Offset
		}
	}
	info, _ := os.Stat(filepath.Clean(path))
	if covered != info.Size() {
		t.Fatalf("covered %d of %d bytes", covered, info.Size())
	}
}
