package runnerengine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/sessions"
)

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
	source := &Source{Roots: []sessions.Root{{Agent: "claude", Home: nativeHome}}, Transcripts: []sessions.TranscriptAdapter{claude.Transcript{}}, Dir: t.TempDir(), All: true, Fast: true}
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

func TestRememberReplacesRestoredSessionWithinHome(t *testing.T) {
	home, otherHome := t.TempDir(), t.TempDir()
	id := "11111111-1111-4111-8111-111111111111"
	key := sessions.Key("claude", id)
	old := sessions.Session{ID: id, Key: key, Agent: "claude", Home: home, File: filepath.Join(home, "old-project", id+".jsonl")}
	other := old
	other.Home, other.File = otherHome, filepath.Join(otherHome, id+".jsonl")
	restored := old
	restored.File = filepath.Join(home, "restored-project", id+".jsonl")
	source := &Source{All: true, Fast: true}
	source.Remember(old)
	source.Remember(other)
	source.Remember(restored)
	for _, fast := range []bool{true, false} {
		source.Fast = fast
		items, _, err := source.Snapshot(context.Background(), "device")
		if err != nil || len(items) != 2 {
			t.Fatalf("restored registration must replace the old file without dropping another home: %v %v", items, err)
		}
		if items[0].File != restored.File || items[1].File != other.File {
			t.Fatalf("snapshot retained the stale native file: %+v", items)
		}
	}
}

func TestSourceScanMapsRunnerHomeWithNativeHome(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	work := t.TempDir()
	id := "11111111-1111-4111-8111-111111111111"
	isolated := filepath.Join(dataDir, "runner", "homes", "lineage-1", "claude")
	mapped := filepath.Join(isolated, "mapped")
	file := filepath.Join(mapped, "projects", claude.EncodeProjectDir(work), id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"type": "user", "sessionId": id, "cwd": work, "version": "2.1.316",
		"message": map[string]string{"role": "user", "content": "mapped runner home"},
	})
	if err := os.WriteFile(file, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	source := &Source{
		Transcripts: []sessions.TranscriptAdapter{claude.Transcript{}},
		Dir:         dataDir,
		NativeHome: func(agent, root string) string {
			if agent == "claude" && root == isolated {
				return mapped
			}
			return root
		},
		All:  true,
		Fast: true,
	}
	if err := source.Scan(ctx, "device"); err != nil {
		t.Fatal(err)
	}
	items, _, err := source.Snapshot(ctx, "device")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Home != mapped {
		t.Fatalf("mapped scan = %+v, want Home=%q", items, mapped)
	}
}

func TestSourceScanSkipsRunnerHomeWhenNativeHomeIsExternal(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	work := t.TempDir()
	id := "22222222-2222-4222-8222-222222222222"
	runnerHome := filepath.Join(dataDir, "runner", "homes", "lineage-2", "claude")
	if err := os.MkdirAll(runnerHome, 0700); err != nil {
		t.Fatal(err)
	}
	externalHome := t.TempDir()
	file := filepath.Join(externalHome, "projects", claude.EncodeProjectDir(work), id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"type": "user", "sessionId": id, "cwd": work, "version": "2.1.316",
		"message": map[string]string{"role": "user", "content": "external native home"},
	})
	if err := os.WriteFile(file, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	source := &Source{
		Transcripts: []sessions.TranscriptAdapter{claude.Transcript{}},
		Dir:         dataDir,
		NativeHome: func(agent, root string) string {
			return externalHome
		},
		All:  true,
		Fast: true,
	}
	if err := source.Scan(ctx, "device"); err != nil {
		t.Fatal(err)
	}
	items, _, err := source.Snapshot(ctx, "device")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("expected external NativeHome runner dir to be skipped, got %+v", items)
	}
}
