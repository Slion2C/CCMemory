package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/sessions"
)

func TestRunnerSnapshotWithOverlappingWorkspaceRoots(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	repo := repoFixture(t, "")
	other := repoFixture(t, "")
	writeCodex(t, home, repo)
	source := &runnerSource{
		dir: t.TempDir(), roots: []sessions.Root{{Agent: "codex", Home: home}},
		worktreeRoots: []string{repo, other, other},
	}
	if err := source.Scan(ctx, "device"); err != nil {
		t.Fatal(err)
	}
	items, spaces, err := source.Snapshot(ctx, "device")
	if err != nil || len(items) != 1 {
		t.Fatalf("snapshot: %d sessions, %v", len(items), err)
	}
	counts := map[string]int{}
	for _, w := range spaces {
		counts[w.CWD]++
	}
	if len(spaces) != 2 || counts[repo] != 1 || counts[other] != 1 {
		t.Fatalf("Hub requires one workspace per CWD; got %v", counts)
	}
}

func TestRunnerDiscoveryRequiresExplicitScan(t *testing.T) {
	ctx := context.Background()
	nativeHome, cwd := t.TempDir(), t.TempDir()
	write := func(id string) string {
		t.Helper()
		file := filepath.Join(nativeHome, "projects", claude.EncodeProjectDir(cwd), id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"type": "user", "sessionId": id, "cwd": cwd, "version": "2.1.316", "message": map[string]string{"role": "user", "content": "discovery fixture"}})
		if err := os.WriteFile(file, append(raw, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	first := "11111111-1111-4111-8111-111111111111"
	write(first)
	source := &runnerSource{roots: []sessions.Root{{Agent: "claude", Home: nativeHome}}, dir: t.TempDir(), all: true, fast: true}
	items, _, err := source.Snapshot(ctx, "device")
	if err != nil || len(items) != 0 {
		t.Fatalf("Snapshot discovered files without Hub scan request: %d %v", len(items), err)
	}
	scanner, ok := any(source).(interface {
		Scan(context.Context, string) error
	})
	if !ok {
		t.Fatal("Runner source has no explicit discovery surface")
	}
	if err := scanner.Scan(ctx, "device"); err != nil {
		t.Fatal(err)
	}
	items, _, err = source.Snapshot(ctx, "device")
	if err != nil || len(items) != 1 || items[0].ID != first {
		t.Fatalf("first explicit scan: %v %v", items, err)
	}
	write("22222222-2222-4222-8222-222222222222")
	for i := 0; i < 3; i++ {
		items, _, err = source.Snapshot(ctx, "device")
		if err != nil || len(items) != 1 {
			t.Fatalf("periodic Snapshot discovered new file: %d %v", len(items), err)
		}
	}
	if err := scanner.Scan(ctx, "device"); err != nil {
		t.Fatal(err)
	}
	items, _, err = source.Snapshot(ctx, "device")
	if err != nil || len(items) != 2 {
		t.Fatalf("requested rescan did not discover new file: %d %v", len(items), err)
	}
	third := "33333333-3333-4333-8333-333333333333"
	file := write(third)
	write("44444444-4444-4444-8444-444444444444")
	source.Remember(sessions.Session{ID: third, Key: sessions.Key("claude", third), Agent: "claude", Home: nativeHome, CWD: cwd, File: file})
	items, _, err = source.Snapshot(ctx, "device")
	if err != nil || len(items) != 3 {
		t.Fatalf("managed file registration discovered an unrelated neighbor: %d %v", len(items), err)
	}
}
