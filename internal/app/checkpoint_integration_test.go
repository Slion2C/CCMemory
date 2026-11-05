package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/content"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/sqlite"
)

// Exercise the production Runner capture, native manifest verifier, SQLite/CAS
// backup and restore and the delegated Git check against one immutable version.
func TestWorkspaceCheckpointDisasterRecovery(t *testing.T) {
	ctx := context.Background()
	remote := filepath.Join(t.TempDir(), "remote.git")
	repoGit(t, filepath.Dir(remote), "init", "--bare", remote)
	cwd := repoFixture(t, remote)
	home := t.TempDir()
	data := t.TempDir()
	id := "11111111-1111-4111-8111-111111111111"
	file := filepath.Join(home, "projects", claude.EncodeProjectDir(cwd), id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456789"
	record, err := json.Marshal(map[string]any{"type": "user", "sessionId": id, "cwd": cwd, "version": "2.1.316", "message": map[string]string{"role": "user", "content": secret}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, append(record, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	source := &runnerSource{dir: data, roots: []sessions.Root{{Agent: "claude", Home: home}}}
	if err = source.Scan(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	p := runnerProtocol(Config{DataDir: data}, source, nil, &runner.Executor{}, map[string]sessions.TranscriptAdapter{"claude": claude.Transcript{}})
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	rt := lineage.Runtime{DeviceID: "a", ID: "runtime", Generation: 1, MachineID: "machine"}
	copy := lineage.Copy{ID: "copy", LineageID: "session", HomeID: canonical, NativeKey: sessions.Key("claude", id), DeviceID: "a", FileInstanceID: "file"}
	r := runner.ProtocolReceipt{Claim: lineage.Claim{Runtime: rt, CopyID: copy.ID}, LineageID: "session", Copy: copy, Run: lineage.Run{Origin: "hub"}}
	cp, err := p.Capture(ctx, r, "quiesced")
	if err != nil {
		t.Fatal(err)
	}
	cp.ID = "checkpoint-fixture"
	if cp.Workspace == nil || cp.Workspace.Redactions == 0 {
		t.Fatal("missing workspace or redaction")
	}
	ref := workspaceRef(r.LineageID, cp.ID)
	if err = gitcheckpoint.Publish(ctx, cwd, cp.Workspace.Remote, ref, cp.Workspace.Commit); err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(databasePath(data))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, digest := range append([]string{cp.Manifest}, cp.Objects...) {
		raw, err := os.ReadFile(filepath.Join(data, "runner", "checkpoint-objects", digest))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("secret published")
		}
		target := filepath.Join(contentfs.ObjectsDir(data), digest[:2], digest)
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(target, raw, 0600); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		_, err = st.FinishBlobUpload(ctx, "", content.BlobObject{SHA256: digest, Size: int64(len(raw)), CreatedAt: now}, content.BlobRef{SHA256: digest, RepoKey: cp.Workspace.RepoKey, Project: cwd, OwnerDeviceID: "a", SessionKey: "device:a:" + copy.NativeKey, Kind: lineage.WorkspaceBlobKind(cp.ID), CreatedAt: now}, now)
		if err != nil {
			t.Fatal(err)
		}
	}
	state := lineage.State{ID: r.LineageID, RepoKey: cp.Workspace.RepoKey, Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp}, Recoverable: true, RecoverableCheckpoint: cp.ID, HistoryHead: cp.CoversThrough}
	if err = st.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		if err := tx.PutRuntime(rt); err != nil {
			return err
		}
		if err := tx.PutState(state); err != nil {
			return err
		}
		if err := tx.PutCopy(copy); err != nil {
			return err
		}
		return tx.Pin(state, copy, cp)
	}); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "hub.db")
	if err = backupCheckpointBundle(ctx, st, Config{DataDir: data, BackupPath: backup}); err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	if _, err = restoreCheckpointBundle(ctx, Config{DataDir: restored, RestorePath: backup}); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(databasePath(restored))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := lineage.New(db, lineage.Options{VerifyCheckpoint: protocolCheckpointVerifier(restored)})
	actor := lineage.Caller{Principal: "device-a", DeviceID: "a", Repos: []string{"*"}}
	s, err := svc.Get(ctx, actor, state.ID)
	if err != nil || s.Recoverable || s.Checkpoints[cp.ID].Recoverability != "git_pending" {
		t.Fatalf("restore gate: %v %v", s, err)
	}
	bundle := filepath.Join(t.TempDir(), "checkpoint.bundle")
	repoGit(t, remote, "bundle", "create", bundle, ref)
	newRemote := filepath.Join(t.TempDir(), "restored-remote.git")
	repoGit(t, filepath.Dir(newRemote), "init", "--bare", newRemote)
	repoGit(t, newRemote, "fetch", bundle, ref+":"+ref)
	repoGit(t, cwd, "remote", "set-url", "origin", newRemote)
	if err = gitcheckpoint.Verify(ctx, cwd, "origin", ref, cp.Workspace.Commit); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Apply(ctx, actor, lineage.Request{Version: lineage.Version, Runtime: rt, LineageID: state.ID, Action: "checkpoint.audit", CheckpointID: cp.ID, RequestID: "audit", Stage: "verified"})
	if err != nil {
		t.Fatal(err)
	}
	s, err = svc.Get(ctx, actor, state.ID)
	if err != nil || !s.Recoverable {
		t.Fatal("audit did not restore readiness", err)
	}
	isolated := filepath.Join(t.TempDir(), "worktree")
	if err := gitcheckpoint.Restore(ctx, cwd, "origin", ref, cp.Workspace.Commit, isolated); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(backup+".objects", cp.Manifest[:2], cp.Manifest)); err != nil {
		t.Fatal(err)
	}
	damaged := t.TempDir()
	report, err := restoreCheckpointBundle(ctx, Config{DataDir: damaged, RestorePath: backup})
	if err != nil || len(report.UnavailableObjects) != 1 {
		t.Fatal(report, err)
	}
	damagedDB, err := sqlite.Open(databasePath(damaged))
	if err != nil {
		t.Fatal(err)
	}
	defer damagedDB.Close()
	damagedState, err := lineage.New(damagedDB, lineage.Options{}).Get(ctx, actor, state.ID)
	if err != nil || damagedState.Recoverable || damagedState.Checkpoints[cp.ID].Recoverability != "cas_unavailable" {
		t.Fatal(damagedState, err)
	}
	original, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(original), secret) {
		t.Fatal("source transcript changed")
	}
}
