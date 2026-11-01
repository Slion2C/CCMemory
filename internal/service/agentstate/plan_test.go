package agentstate

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func mustResolveCWD(t *testing.T, cwd string) string {
	t.Helper()
	absolute, err := filepath.Abs(cwd)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestPlanRestoreComputesTargetWithoutWriting(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	cwd := t.TempDir()
	target := targetFor(t, cwd)

	before := fileSnapshot(t, target.Home)
	plan, err := PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	after := fileSnapshot(t, target.Home)

	if len(before) != 0 || len(after) != 0 {
		t.Fatalf("PlanRestore wrote to the target: %v -> %v", before, after)
	}
	if len(plan.Files) != 4 {
		t.Fatalf("files = %+v", plan.Files)
	}
	if plan.Files[len(plan.Files)-1].Kind != KindTranscript {
		t.Fatalf("main transcript must be last: %+v", plan.Files)
	}
	resolved := mustResolveCWD(t, cwd)
	if plan.Target.CWD != resolved {
		t.Fatalf("target cwd = %q, want %q", plan.Target.CWD, resolved)
	}
	if plan.ProjectDir != filepath.Join(target.Home, "projects", EncodeProjectDir(resolved)) {
		t.Fatalf("project dir = %q", plan.ProjectDir)
	}
	main := plan.Files[len(plan.Files)-1]
	if main.TargetSHA == main.SourceSHA {
		t.Fatal("main transcript must be rewritten for the new cwd")
	}
	for _, file := range plan.Files[:len(plan.Files)-1] {
		if isTranscriptKind(file.Kind) {
			if file.TargetSHA == file.SourceSHA {
				t.Fatalf("%s must also be rewritten for the new cwd", file.Logical)
			}
		} else if file.TargetSHA != file.SourceSHA {
			t.Fatalf("%s should not be rewritten", file.Logical)
		}
		if file.Skip {
			t.Fatalf("%s unexpectedly skipped on an empty target", file.Logical)
		}
	}
	if len(plan.CreateDirs) == 0 {
		t.Fatal("plan must list directories to create")
	}
	for _, dir := range plan.CreateDirs {
		if !withinDir(target.Home, dir) {
			t.Fatalf("directory outside target home: %s", dir)
		}
	}
}

func TestPlanRestoreBlocksInvalidTargets(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	cwd := t.TempDir()

	cases := []struct {
		name   string
		mutate func(*Target)
		want   error
	}{
		{"os", func(tg *Target) {
			if runtime.GOOS == "linux" {
				tg.OS = "windows"
			} else {
				tg.OS = "linux"
			}
		}, ErrTargetOSMismatch},
		{"old cli", func(tg *Target) { tg.AgentVersion = "2.1.295" }, ErrCLIVersionIncompatible},
		{"new cli", func(tg *Target) { tg.AgentVersion = "2.2.0" }, ErrCLIVersionIncompatible},
		{"bad cli", func(tg *Target) { tg.AgentVersion = "nope" }, ErrCLIVersionIncompatible},
		{"missing home", func(tg *Target) { tg.Home = filepath.Join(t.TempDir(), "absent") }, ErrTargetHomeMissing},
		{"missing cwd", func(tg *Target) { tg.CWD = filepath.Join(t.TempDir(), "absent") }, ErrTargetCWDMissing},
		{"relative cwd", func(tg *Target) { tg.CWD = "relative" }, ErrTargetCWDMissing},
		{"auth", func(tg *Target) { tg.AuthReady = false; tg.AuthDetail = "未登录" }, ErrAuthNotReady},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := targetFor(t, cwd)
			tc.mutate(&target)
			if _, err := PlanRestore(result.Manifest, staged, target); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestPlanRestoreRejectsChangedOrMissingStagedFiles(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())

	modified := Staged{Root: staged.Root, Files: map[string]string{}}
	maps.Copy(modified.Files, staged.Files)
	first := result.Manifest.Files[0].Path
	if err := os.WriteFile(staged.Files[first], []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanRestore(result.Manifest, staged, target); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("changed staged file error = %v", err)
	}

	delete(modified.Files, first)
	if _, err := PlanRestore(result.Manifest, modified, target); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("missing staged file error = %v", err)
	}
}

func TestPlanRestoreRejectsTargetCollision(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	cwd := t.TempDir()
	target := targetFor(t, cwd)
	resolved := mustResolveCWD(t, cwd)
	projectDir := filepath.Join(target.Home, "projects", EncodeProjectDir(resolved))
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, testSessionID+".jsonl"), []byte("different"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanRestore(result.Manifest, staged, target); !errors.Is(err, ErrTargetCollision) {
		t.Fatalf("error = %v", err)
	}
}

func TestPlanRestoreWarnsOnOlderTargetCLI(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	target.AgentVersion = "2.1.300"
	plan, err := PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Warnings) != 1 {
		t.Fatalf("warnings = %v", plan.Warnings)
	}
}

func TestPlanRestoreRejectsSymlinkedProjectsRoot(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	probeTarget := filepath.Join(t.TempDir(), "probe-target")
	if err := os.WriteFile(probeTarget, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(probeTarget, probeTarget+"-link"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(target.Home, "projects")); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanRestore(result.Manifest, staged, target); !errors.Is(err, ErrTargetCollision) {
		t.Fatalf("error = %v", err)
	}
}

func TestPlanRestoreMarksAppliedFilesAsSkipped(t *testing.T) {
	result, staged := exportToStaged(t, newClaudeFixture(t))
	target := targetFor(t, t.TempDir())
	plan, err := PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	replanned, err := PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range replanned.Files {
		if !file.Skip {
			t.Fatalf("%s should be skipped after a successful apply", file.Logical)
		}
	}
}
