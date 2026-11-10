package statetest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"

	agentstate "agentrepo/internal/agentstate"
)

func TestApplyRestoreWritesRewrittenSession(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	plan, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	main := plan.Files[len(plan.Files)-1]
	if lines := strings.Count(readTestFile(t, main.Dst), "\n"); lines != 2 {
		t.Fatalf("main transcript lines = %d", lines)
	}
	for _, file := range plan.Files {
		if agentstate.IsTranscriptKind(file.Kind) {
			assertCWD(t, file.Dst, plan.Target.CWD)
			continue
		}
		if got, want := readTestFile(t, file.Dst), readTestFile(t, file.Source); got != want {
			t.Fatalf("%s changed during apply", file.Logical)
		}
	}
	if _, err := os.Stat(main.Dst); err != nil {
		t.Fatalf("main transcript missing: %v", err)
	}
}

// assertCWD checks every record in a transcript names the restored cwd.
func assertCWD(t *testing.T, path, want string) {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSuffix(readTestFile(t, path), "\n"), "\n") {
		var record struct {
			CWD string `json:"cwd"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if record.CWD != want {
			t.Fatalf("%s: cwd = %q, want %q", path, record.CWD, want)
		}
	}
}

func TestApplyRestoreIsIdempotent(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	plan, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	before := fileSnapshot(t, target.Home)

	replanned, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), replanned); err != nil {
		t.Fatal(err)
	}
	after := fileSnapshot(t, target.Home)
	if len(before) != len(after) {
		t.Fatalf("file count changed: %d -> %d", len(before), len(after))
	}
	for path, want := range before {
		if got := after[path]; got != want {
			t.Fatalf("second apply rewrote %s", path)
		}
	}
}

func TestApplyRestoreUpdatesBoundHomeAndRejectsConcurrentChanges(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	engine := testStateEngine()
	plan, err := engine.PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	main := plan.Files[len(plan.Files)-1]
	want := readTestFile(t, main.Dst)
	if err := os.WriteFile(main.Dst, []byte("previous native state"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.PlanRestore(result.Manifest, staged, target); !errors.Is(err, agentstate.ErrTargetCollision) {
		t.Fatal("unbound restore allowed overwrite", err)
	}
	target.ReplaceExisting = true
	plan, err = engine.PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(main.Dst, []byte("concurrent writer"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); !errors.Is(err, agentstate.ErrPlanChanged) {
		t.Fatal("concurrent mutation accepted", err)
	}
	plan, err = engine.PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, main.Dst); got != want {
		t.Fatal("native state not replaced in place")
	}
}

func TestApplyRestoreStopsBeforeMainTranscriptOnCompanionFailure(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	plan, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Files[0].Kind == agentstate.KindTranscript {
		t.Fatal("test needs a companion first")
	}
	if err := os.Remove(plan.Files[0].Source); err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err == nil {
		t.Fatal("missing staged companion must fail")
	}
	main := plan.Files[len(plan.Files)-1]
	if _, err := os.Stat(main.Dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("main transcript must not exist after a companion failure")
	}
	assertNoTempFiles(t, filepath.Dir(main.Dst))
}

func TestApplyRestoreDetectsChangedStagedContent(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	plan, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan.Files[0].Source, []byte("changed after plan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); !errors.Is(err, agentstate.ErrPlanChanged) {
		t.Fatalf("error = %v", err)
	}
}

func TestApplyRestoreDetectsDestinationRace(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	plan, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	main := plan.Files[len(plan.Files)-1]
	if err := os.MkdirAll(filepath.Dir(main.Dst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(main.Dst, []byte("someone else"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); !errors.Is(err, agentstate.ErrTargetCollision) {
		t.Fatalf("error = %v", err)
	}
}

func TestApplyRestoreVerifiesSkippedDestination(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	plan, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	replanned, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replanned.Files[0].Dst, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), replanned); !errors.Is(err, agentstate.ErrPlanChanged) {
		t.Fatalf("error = %v", err)
	}
}

func TestApplyRestoreRejectsSymlinkedSkippedDestination(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	plan, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	probeTarget := filepath.Join(t.TempDir(), "probe-target")
	if err := os.WriteFile(probeTarget, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(probeTarget, probeTarget+"-link"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	replanned, err := testStateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	victim := replanned.Files[0].Dst
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(probeTarget, victim); err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), replanned); !errors.Is(err, agentstate.ErrUnsafePath) {
		t.Fatalf("error = %v", err)
	}
}

func TestApplyRestoreRejectsDestinationOutsideHome(t *testing.T) {
	home := t.TempDir()
	plan := agentstate.Plan{
		Manifest: agentstate.Manifest{Agent: claude.Agent},
		Target:   agentstate.Target{OS: runtime.GOOS, Home: home},
		Files: []agentstate.PlannedFile{{
			Logical:   "projects/x/s/s.jsonl",
			Dst:       filepath.Join(t.TempDir(), "outside.jsonl"),
			Kind:      agentstate.KindCompanion,
			SourceSHA: strings.Repeat("a", 64),
			TargetSHA: strings.Repeat("a", 64),
		}},
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); !errors.Is(err, agentstate.ErrUnsafePath) {
		t.Fatalf("error = %v", err)
	}
	empty := agentstate.Plan{Target: agentstate.Target{OS: runtime.GOOS}, Files: plan.Files}
	if err := testStateEngine().ApplyRestore(context.Background(), empty); !errors.Is(err, agentstate.ErrTargetHomeMissing) {
		t.Fatalf("empty home error = %v", err)
	}
}

func TestApplyRestoreRejectsEmptyPlanAndCancellation(t *testing.T) {
	empty := agentstate.Plan{Target: agentstate.Target{OS: runtime.GOOS, Home: t.TempDir()}}
	if err := testStateEngine().ApplyRestore(context.Background(), empty); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("empty plan error = %v", err)
	}

	result, staged := exportToStaged(t, newClaudeFixture(t))
	plan, err := testStateEngine().PlanRestore(result.Manifest, staged, targetFor(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := testStateEngine().ApplyRestore(ctx, plan); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled apply error = %v", err)
	}
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".agentrepo-state-") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}
