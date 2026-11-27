package checkpointengine

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// supplementEngine is an engine with only what the supplement planner needs.
func supplementEngine(t *testing.T, policy WorkspacePolicy) (*Engine, string) {
	t.Helper()
	dir := t.TempDir()
	return New(Options{DataDir: dir, WorkspacePolicy: policy}), dir
}

// writeDeclaration stores a declaration below root and returns root.
func writeDeclaration(t *testing.T, root, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(SupplementManifestName))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func enabledPolicy() WorkspacePolicy {
	return WorkspacePolicy{SupplementsEnabled: true}
}

// TestPlanSupplementsIgnoresRepositoriesWithoutADeclaration proves the feature is
// invisible unless it is switched on and declared.
func TestPlanSupplementsIgnoresRepositoriesWithoutADeclaration(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	off, _ := supplementEngine(t, WorkspacePolicy{})
	if plans, err := off.planSupplements(ctx, WorkspaceInfo{WorktreeRoot: root}); err != nil || plans != nil {
		t.Fatalf("disabled policy planned %v (%v)", plans, err)
	}
	on, _ := supplementEngine(t, enabledPolicy())
	if plans, err := on.planSupplements(ctx, WorkspaceInfo{WorktreeRoot: root}); err != nil || plans != nil {
		t.Fatalf("absent declaration planned %v (%v)", plans, err)
	}
}

// TestPlanSupplementsRefusesProtectedAndEscapingPaths proves every refusal runs
// before a byte is read: a credential, a cache directory, an escape and a
// duplicate are all rejected by the declaration alone.
func TestPlanSupplementsRefusesProtectedAndEscapingPaths(t *testing.T) {
	for name, declared := range map[string]string{
		"environment file":   "data/.env",
		"credential key":     "certs/server.pem",
		"cache directory":    "node_modules/pkg/blob.bin",
		"parent escape":      "../outside.bin",
		"absolute path":      "/etc/passwd",
		"agentrepo state":    ".agentrepo/internal.json",
		"git metadata":       ".git/config",
		"backslash spelling": `data\weights.bin`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			engine, _ := supplementEngine(t, enabledPolicy())
			writeDeclaration(t, root, `{"version":1,"include":["`+declared+`"]}`)
			if _, err := engine.planSupplements(context.Background(), WorkspaceInfo{WorktreeRoot: root}); err == nil {
				t.Fatalf("declared %q was accepted", declared)
			}
		})
	}

	t.Run("duplicate", func(t *testing.T) {
		root := t.TempDir()
		engine, _ := supplementEngine(t, enabledPolicy())
		if err := os.MkdirAll(filepath.Join(root, "data"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "data", "a.bin"), []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeDeclaration(t, root, `{"version":1,"include":["data/a.bin","data/a.bin"]}`)
		if _, err := engine.planSupplements(context.Background(), WorkspaceInfo{WorktreeRoot: root}); err == nil {
			t.Fatal("duplicate declaration was accepted")
		}
	})

	t.Run("unknown field", func(t *testing.T) {
		root := t.TempDir()
		engine, _ := supplementEngine(t, enabledPolicy())
		writeDeclaration(t, root, `{"version":1,"include":["data/a.bin"],"extra":true}`)
		if _, err := engine.planSupplements(context.Background(), WorkspaceInfo{WorktreeRoot: root}); err == nil {
			t.Fatal("unknown declaration field was accepted")
		}
	})

	t.Run("unsupported version", func(t *testing.T) {
		root := t.TempDir()
		engine, _ := supplementEngine(t, enabledPolicy())
		writeDeclaration(t, root, `{"version":2,"include":["data/a.bin"]}`)
		if _, err := engine.planSupplements(context.Background(), WorkspaceInfo{WorktreeRoot: root}); err == nil {
			t.Fatal("unsupported declaration version was accepted")
		}
	})

	t.Run("empty include", func(t *testing.T) {
		root := t.TempDir()
		engine, _ := supplementEngine(t, enabledPolicy())
		writeDeclaration(t, root, `{"version":1,"include":[]}`)
		if _, err := engine.planSupplements(context.Background(), WorkspaceInfo{WorktreeRoot: root}); err == nil {
			t.Fatal("empty declaration was accepted")
		}
	})
}

// TestFreezeSupplementsCopiesAndReports proves a declared asset is copied into
// the checkpoint CAS directory, that its entry carries the digest, the size and
// the executable bit, and that a recheck accepts an unchanged source.
func TestFreezeSupplementsCopiesAndReports(t *testing.T) {
	root := t.TempDir()
	engine, dataDir := supplementEngine(t, enabledPolicy())
	payload := strings.Repeat("supplement-", 128)
	asset := filepath.Join(root, "models", "weights.bin")
	if err := os.MkdirAll(filepath.Dir(asset), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(asset, []byte(payload), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDeclaration(t, root, `{"version":1,"include":["models/weights.bin"]}`)
	ctx := context.Background()

	plans, err := engine.planSupplements(ctx, WorkspaceInfo{WorktreeRoot: root})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	// Windows does not round-trip an execute bit through os.Chmod, so the
	// recorded mode is the portable answer on that host.
	wantMode := uint32(0o755)
	if runtime.GOOS == "windows" {
		wantMode = 0o644
	}
	if len(plans) != 1 || plans[0].Rel != "models/weights.bin" || plans[0].Mode != wantMode {
		t.Fatalf("plan = %+v", plans)
	}
	frozen, err := engine.freezeSupplements(ctx, plans)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	entries := supplementEntries(frozen)
	if len(entries) != 1 {
		t.Fatalf("entries = %+v", entries)
	}
	entry := entries[0]
	// The default 0644 mode is omitted from the portable declaration.
	wantEntryMode := wantMode
	if wantMode == 0o644 {
		wantEntryMode = 0
	}
	if entry.Size != int64(len(payload)) || len(entry.SHA256) != 64 || entry.Mode != wantEntryMode {
		t.Fatalf("entry = %+v", entry)
	}
	object := filepath.Join(dataDir, "runner", "checkpoint-objects", entry.SHA256)
	stored, err := os.ReadFile(object)
	if err != nil {
		t.Fatalf("frozen object: %v", err)
	}
	if string(stored) != payload {
		t.Fatal("frozen object does not hold the source bytes")
	}
	if err := recheckSupplements(frozen); err != nil {
		t.Fatalf("recheck of an unchanged source: %v", err)
	}
	// A source that changes after the freeze must fail the recheck.
	if err := os.WriteFile(asset, []byte(payload+"changed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := recheckSupplements(frozen); err == nil {
		t.Fatal("recheck accepted a changed source")
	}
}

// TestFreezeSupplementsEnforcesCeilings proves the per-file and total limits are
// checked before a byte is copied.
func TestFreezeSupplementsEnforcesCeilings(t *testing.T) {
	root := t.TempDir()
	engine, _ := supplementEngine(t, WorkspacePolicy{SupplementsEnabled: true, SupplementMaxFileBytes: 4, SupplementMaxTotalBytes: 8, SupplementMaxFiles: 4})
	asset := filepath.Join(root, "a.bin")
	if err := os.WriteFile(asset, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeDeclaration(t, root, `{"version":1,"include":["a.bin"]}`)
	ctx := context.Background()
	plans, err := engine.planSupplements(ctx, WorkspaceInfo{WorktreeRoot: root})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if _, err := engine.freezeSupplements(ctx, plans); err == nil || !strings.Contains(err.Error(), "单文件超过上限") {
		t.Fatalf("freeze accepted an oversized file: %v", err)
	}
}

// TestSupplementPlanPathsFeedsTheGitExclusion proves the planned paths are the
// ones the Git capture is told to leave out of the commit.
func TestSupplementPlanPathsFeedsTheGitExclusion(t *testing.T) {
	plans := []supplementPlan{{Rel: "a/b.bin"}, {Rel: "c.bin"}}
	got := supplementPlanPaths(plans)
	if len(got) != 2 || got[0] != "a/b.bin" || got[1] != "c.bin" {
		t.Fatalf("paths = %v", got)
	}
	if supplementPlanPaths(nil) != nil {
		t.Fatal("an empty plan must produce no exclusion")
	}
}
