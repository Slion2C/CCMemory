package hub

import (
	"context"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/model"
)

func workspaceFrame() model.RunnerFrame {
	return model.RunnerFrame{Type: "workspaces", Workspaces: []model.RepoWorkspace{
		{CWD: "/a/demo", WorktreeRoot: "/a/demo", RemoteURL: "https://user:secret@GitHub.com/Org/Demo.git?token=secret", RepoKey: "forged", DeviceID: "forged", IsGit: true, HeadSHA: strings.Repeat("a", 40), StatusKnown: true, Clean: true},
		{CWD: "/b/other", WorktreeRoot: "/b/other", RemoteURL: "git@github.com:org/other.git", IsGit: true},
	}, Sessions: []model.Session{{Key: "codex:one", CWD: "/a/demo", Project: "legacy-demo", Updated: time.Now()}, {Key: "codex:two", CWD: "/b/other", Project: "legacy-other", Updated: time.Now()}}}
}

func TestDeviceSnapshotEnforcesPairingScopesAndSanitizes(t *testing.T) {
	for _, grant := range []string{"git:github.com/org/demo", "demo", "legacy-demo"} {
		t.Run(grant, func(t *testing.T) {
			store := openAuthStore(t)
			d := NewDevices(store, nil)
			ctx := context.Background()
			code, err := d.CreatePairing(ctx, "desk", []string{grant})
			if err != nil {
				t.Fatal(err)
			}
			const id = "dev-scoped01"
			if _, err = d.Pair(ctx, model.PairRequest{Token: code.Token, DeviceID: id, RuntimeID: "runtime-scoped01"}); err != nil {
				t.Fatal(err)
			}
			frame := workspaceFrame()
			if err = d.ApplyWorkspaces(ctx, id, frame); err != nil {
				t.Fatal(err)
			}
			items, err := store.ListActiveSessions(ctx)
			if err != nil || len(items) != 1 || items[0].RepoKey != "git:github.com/org/demo" || items[0].DeviceID != id {
				t.Fatalf("sessions %+v %v", items, err)
			}
			ws, err := store.Workspaces(ctx)
			if err != nil || len(ws) != 1 || strings.Contains(ws[0].RemoteURL, "secret") || strings.Contains(ws[0].RemoteURL, "@") || ws[0].DeviceID != id {
				t.Fatalf("workspaces %+v %v", ws, err)
			}
			// Validation failure must retain the previous complete snapshot.
			frame.Workspaces = append(frame.Workspaces, frame.Workspaces[0])
			if err = d.ApplyWorkspaces(ctx, id, frame); err == nil {
				t.Fatal("accepted duplicate path")
			}
			items, err = store.ListActiveSessions(ctx)
			if err != nil || len(items) != 1 {
				t.Fatal("failed frame removed previous snapshot")
			}
			if err = d.Revoke(ctx, id); err != nil {
				t.Fatal(err)
			}
			if err = d.ApplyWorkspaces(ctx, id, workspaceFrame()); err == nil {
				t.Fatal("revoked runner ingested snapshot")
			}
			items, err = store.ListActiveSessions(ctx)
			if err != nil || len(items) != 0 {
				t.Fatal("revoked sessions visible")
			}
			ws, err = store.Workspaces(ctx)
			if err != nil || len(ws) != 0 {
				t.Fatal("revoked mappings visible")
			}
		})
	}
}

func TestRePairNarrowingGrantClearsOldSnapshot(t *testing.T) {
	store := openAuthStore(t)
	d := NewDevices(store, nil)
	ctx := context.Background()
	closed := false
	for i, grant := range []string{"*", "demo"} {
		code, err := d.CreatePairing(ctx, "desk", []string{grant})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.Pair(ctx, model.PairRequest{Token: code.Token, DeviceID: "dev-repair01", RuntimeID: "runtime-repair01"}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err = d.ApplyWorkspaces(ctx, "dev-repair01", workspaceFrame()); err != nil {
				t.Fatal(err)
			}
			d.Register("dev-repair01", func() { closed = true })
		}
	}
	if !closed || d.Online("dev-repair01") {
		t.Fatal("re-pair left an old token socket connected")
	}
	items, err := store.ListActiveSessions(ctx)
	if err != nil || len(items) != 0 {
		t.Fatalf("old snapshot survived scope change %+v %v", items, err)
	}
}

func TestLocalDirectoryExcludesRunnerSnapshots(t *testing.T) {
	svc, err := OpenLocal(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("test")
	ctx := context.Background()
	d := svc.DeviceHub()
	code, err := d.CreatePairing(ctx, "remote", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Pair(ctx, model.PairRequest{Token: code.Token, DeviceID: "dev-localtest01", RuntimeID: "runtime-localtest01"}); err != nil {
		t.Fatal(err)
	}
	if err = d.ApplyWorkspaces(ctx, "dev-localtest01", workspaceFrame()); err != nil {
		t.Fatal(err)
	}
	items, _, err := svc.List()
	if err != nil || len(items) != 0 {
		t.Fatalf("local directory exposed remote sessions %+v %v", items, err)
	}
}
