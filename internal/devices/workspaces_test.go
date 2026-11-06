package devices_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
	"agentrepo/internal/testsupport"
)

func workspaceFrame() devices.Presence {
	return devices.Presence{Type: "workspaces", Workspaces: []sessions.RepoWorkspace{
		{CWD: "/a/demo", WorktreeRoot: "/a/demo", RemoteURL: "https://user:secret@GitHub.com/Org/Demo.git?token=secret", RepoKey: "forged", DeviceID: "forged", IsGit: true, HeadSHA: strings.Repeat("a", 40), StatusKnown: true, Clean: true},
		{CWD: "/b/other", WorktreeRoot: "/b/other", RemoteURL: "git@github.com:org/other.git", IsGit: true},
	}, Sessions: []sessions.Session{{Key: "codex:one", CWD: "/a/demo", Project: "legacy-demo", Updated: time.Now()}, {Key: "codex:two", CWD: "/b/other", Project: "legacy-other", Updated: time.Now()}}}
}

func TestScanRequestsAreTargetedAndSeparateFromExecutionWakeups(t *testing.T) {
	d := devices.NewDevices(nil, nil)
	a, detachA := d.SubscribeScan("a")
	defer detachA()
	b, detachB := d.SubscribeScan("b")
	defer detachB()
	wake, detachWake := d.SubscribeRefresh()
	defer detachWake()
	d.BroadcastRefresh()
	select {
	case <-wake:
	default:
		t.Fatal("execution wakeup missing")
	}
	select {
	case <-a:
		t.Fatal("execution wakeup requested a scan")
	default:
	}
	d.RequestScan("a")
	d.RequestScan("a")
	select {
	case <-a:
	default:
		t.Fatal("targeted scan missing")
	}
	select {
	case <-a:
		t.Fatal("pending duplicate scans not coalesced")
	default:
	}
	select {
	case <-b:
		t.Fatal("targeted scan reached another device")
	default:
	}
	select {
	case <-wake:
		t.Fatal("scan sent an execution wakeup")
	default:
	}
	d.RequestScan("")
	select {
	case <-a:
	default:
		t.Fatal("broadcast scan missed a")
	}
	select {
	case <-b:
	default:
		t.Fatal("broadcast scan missed b")
	}
}

func TestDeviceSnapshotEnforcesPairingScopesAndSanitizes(t *testing.T) {
	for _, grant := range []string{"git:github.com/org/demo", "demo", "/a/demo"} {
		t.Run(grant, func(t *testing.T) {
			store := testsupport.OpenAuthStore(t)
			d := devices.NewDevices(store, nil)
			ctx := context.Background()
			code, err := d.CreatePairing(ctx, "desk", []string{grant})
			if err != nil {
				t.Fatal(err)
			}
			const id = "dev-scoped01"
			if _, err = d.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-scoped01"}); err != nil {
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

func TestDeviceSnapshotDerivesProjectBeforeAuthorization(t *testing.T) {
	store := testsupport.OpenAuthStore(t)
	d := devices.NewDevices(store, nil)
	ctx := context.Background()
	code, err := d.CreatePairing(ctx, "desk", []string{"/allowed"})
	if err != nil {
		t.Fatal(err)
	}
	const id = "dev-forged-project"
	if _, err = d.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-forged-project"}); err != nil {
		t.Fatal(err)
	}
	frame := devices.Presence{
		Workspaces: []sessions.RepoWorkspace{{
			CWD: "/secret", WorktreeRoot: "/secret", RemoteURL: "https://host/org/secret.git", IsGit: true,
		}},
		Sessions: []sessions.Session{{Key: "codex:forged", CWD: "/secret", Project: "/allowed", Updated: time.Now()}},
	}
	if err = d.ApplyWorkspaces(ctx, id, frame); err != nil {
		t.Fatal(err)
	}
	items, err := store.ListActiveSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("forged project admitted an unauthorized session: %+v", items)
	}
	workspaces, err := store.Workspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(workspaces) != 0 {
		t.Fatalf("workspace path survived without an authorized session: %+v", workspaces)
	}
}

func TestDeviceSnapshotPreservesRepeatedGitSuffixAcrossStorage(t *testing.T) {
	store := testsupport.OpenAuthStore(t)
	d := devices.NewDevices(store, nil)
	ctx := context.Background()
	code, err := d.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const id = "dev-repeated-git"
	if _, err = d.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-repeated-git"}); err != nil {
		t.Fatal(err)
	}
	const key = "git:host/org/demo.git"
	frame := devices.Presence{
		Workspaces: []sessions.RepoWorkspace{{CWD: "/work/demo", WorktreeRoot: "/work/demo", RemoteURL: "https://user:secret@host/org/demo.git.git", IsGit: true}},
		Sessions:   []sessions.Session{{Key: "codex:repeated", CWD: "/work/demo", Project: "/work/demo", Updated: time.Now()}},
	}
	if err = d.ApplyWorkspaces(ctx, id, frame); err != nil {
		t.Fatal(err)
	}
	items, err := store.ListActiveSessions(ctx)
	if err != nil || len(items) != 1 || items[0].RepoKey != key {
		t.Fatalf("stored session identity = %+v, err=%v", items, err)
	}
	workspaces, err := store.Workspaces(ctx)
	if err != nil || len(workspaces) != 1 || workspaces[0].RepoKey != key || workspaces[0].RemoteURL != "https://host/org/demo.git.git" {
		t.Fatalf("stored workspace identity = %+v, err=%v", workspaces, err)
	}
}

func TestRePairNarrowingGrantClearsOldSnapshot(t *testing.T) {
	store := testsupport.OpenAuthStore(t)
	d := devices.NewDevices(store, nil)
	ctx := context.Background()
	closed := false
	for i, grant := range []string{"*", "demo"} {
		code, err := d.CreatePairing(ctx, "desk", []string{grant})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: "dev-repair01", RuntimeID: "runtime-repair01"}); err != nil {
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

func TestOldConnectionWorkspaceFrameCannotRestoreAfterRepair(t *testing.T) {
	store := testsupport.OpenAuthStore(t)
	d := devices.NewDevices(store, nil)
	ctx := context.Background()
	code, err := d.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const id = "dev-generation01"
	token, err := d.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-generation01"})
	if err != nil {
		t.Fatal(err)
	}
	generation, unregister, err := d.AttachWithGeneration(ctx, token, func() {})
	if err != nil {
		t.Fatal(err)
	}
	unregister()
	code, err = d.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-generation02"}); err != nil {
		t.Fatal(err)
	}
	if err = d.ApplyWorkspacesForGeneration(ctx, id, generation, workspaceFrame()); !errors.Is(err, devices.ErrDeviceToken) {
		t.Fatalf("stale generation accepted frame: %v", err)
	}
	workspaces, err := store.Workspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(workspaces) != 0 {
		t.Fatalf("stale frame restored snapshot: %+v", workspaces)
	}
}

func TestNonGitWorkspaceCannotClaimRemoteIdentity(t *testing.T) {
	store := testsupport.OpenAuthStore(t)
	d := devices.NewDevices(store, nil)
	ctx := context.Background()
	code, err := d.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const id = "dev-fake-git01"
	if _, err = d.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-fake-git01"}); err != nil {
		t.Fatal(err)
	}
	if err = d.ApplyWorkspaces(ctx, id, devices.Presence{
		Workspaces: []sessions.RepoWorkspace{{CWD: "/plain", RemoteURL: "https://host/org/forged.git", IsGit: false, HeadSHA: strings.Repeat("a", 40), StatusKnown: true, Clean: true}},
		Sessions:   []sessions.Session{{Key: "codex:fake", CWD: "/plain", Updated: time.Now()}},
	}); err != nil {
		t.Fatal(err)
	}
	workspaces, err := store.Workspaces(ctx)
	if err != nil || len(workspaces) != 1 {
		t.Fatalf("workspace = %+v err=%v", workspaces, err)
	}
	if workspaces[0].RemoteURL != "" || !workspaces[0].LocalOnly || strings.HasPrefix(workspaces[0].RepoKey, "git:") || workspaces[0].HeadSHA != "" || workspaces[0].StatusKnown || workspaces[0].Clean {
		t.Fatalf("forged non-Git identity persisted: %+v", workspaces[0])
	}
}

func TestLocalDirectoryExcludesRunnerSnapshots(t *testing.T) {
	svc, err := testsupport.OpenLocal(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("test")
	ctx := context.Background()
	d := svc.DeviceHub()
	code, err := d.CreatePairing(ctx, "remote", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: "dev-localtest01", RuntimeID: "runtime-localtest01"}); err != nil {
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
