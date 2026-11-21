package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/content"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/sqlite"
)

func TestCheckpointRejectsStructuredCredentials(t *testing.T) {
	// Structured secret-bearing values still fail closed: an object/array can
	// carry recoverable credential text (a nested cleartext field, a token list).
	for _, raw := range []string{`{"password":{"cleartext":"abc"}}`, `{"api_key":[2345]}`} {
		if _, _, err := checkpointengine.RedactRecord([]byte(raw)); err == nil {
			t.Fatalf("unsafe structured credential passed redaction: %s", raw)
		}
	}
	// Plain scalars are masked in place, not rejected: `"max_token": 4096`,
	// `"private": false` and `"token": null` are ordinary configuration values and
	// must not veto an otherwise valid workspace checkpoint.
	for _, raw := range []string{`{"api_key":2345}`, `{"private":false}`, `{"token":null}`} {
		if _, _, err := checkpointengine.RedactRecord([]byte(raw)); err != nil {
			t.Fatalf("scalar secret-like field rejected the checkpoint: %s: %v", raw, err)
		}
	}
}

// Exercise the production Runner capture, native manifest verifier, SQLite/CAS
// backup and restore and the delegated Git check against one immutable version.
func TestWorkspaceCheckpointDisasterRecovery(t *testing.T) {
	installSyntheticVerifier(t)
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
	source := &runnerengine.Source{Dir: data, Roots: []sessions.Root{{Agent: "claude", Home: home}}, Transcripts: []sessions.TranscriptAdapter{claude.Transcript{}}}
	if err = source.Scan(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	p := runnerProtocol(Config{DataDir: data, RunnerConfig: RunnerConfig{stateEngine: testVerifiedEngine(), resumeProbe: testVerifier{}}}, source, nil, &runner.Executor{}, map[string]sessions.TranscriptAdapter{"claude": claude.Transcript{}})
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
	if cp.Code != nil {
		t.Fatal("Git workspace must not capture a competing raw-byte code bundle")
	}
	if cp.Workspace == nil || cp.Workspace.Redactions == 0 {
		t.Fatal("missing workspace or redaction")
	}
	ref := runnerengine.WorkspaceRef(r.LineageID, cp.ID)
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
	state := lineage.State{ID: r.LineageID, RepoKey: cp.Workspace.RepoKey, Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp}, Restorable: true, RestorableCheckpoint: cp.ID, HistoryHead: cp.CoversThrough}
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
	svc := lineage.New(db, lineage.Options{VerifyCheckpoint: hubCheckpointVerifier(restored)})
	actor := lineage.Caller{Principal: "device-a", DeviceID: "a", Repos: []string{"*"}}
	s, err := svc.Get(ctx, actor, state.ID)
	if err != nil || s.Recoverable || s.Checkpoints[cp.ID].Recoverability != "git_pending" {
		t.Fatalf("restore gate: %v %v", s, err)
	}
	admin := lineage.Caller{Admin: true}
	if err := svc.DiscardWorkspace(ctx, admin, state.ID, cp.ID); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("latest checkpoint deletion: %v", err)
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
	audit := lineage.Request{Version: lineage.Version, Runtime: rt, LineageID: state.ID, Action: "checkpoint.audit", CheckpointID: cp.ID, RequestID: "audit", Stage: "verified"}
	t.Run("Git and native object audit allow an unproven recovery attempt", func(t *testing.T) {
		other := t.TempDir()
		if _, err := restoreCheckpointBundle(ctx, Config{DataDir: other, RestorePath: backup}); err != nil {
			t.Fatal(err)
		}
		unproved, err := sqlite.Open(databasePath(other))
		if err != nil {
			t.Fatal(err)
		}
		defer unproved.Close()
		production := lineage.New(unproved, lineage.Options{VerifyCheckpoint: protocolCheckpointVerifier(other)})
		if _, err = production.Apply(ctx, actor, audit); err != nil {
			t.Fatal(err)
		}
		st, err := production.Get(ctx, actor, state.ID)
		if err != nil || !st.Restorable || st.Checkpoints[cp.ID].Recoverability != "partial" {
			t.Fatal("verified objects did not allow a recovery attempt", err)
		}
	})
	_, err = svc.Apply(ctx, actor, audit)
	if err != nil {
		t.Fatal(err)
	}
	s, err = svc.Get(ctx, actor, state.ID)
	if err != nil || !s.Restorable {
		t.Fatal("audit did not restore readiness", err)
	}
	// An old version shares all CAS objects with the current version. Its
	// source Runner may acknowledge deletion only after no fork needs it.
	old := s.Checkpoints[cp.ID]
	old.ID = "older-fixture"
	old.SavedAt = old.SavedAt.Add(-time.Hour)
	fork := lineage.State{ID: "child-fixture", RepoKey: s.RepoKey, Checkpoints: map[string]lineage.Checkpoint{old.ID: old}}
	if err := db.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		s.Checkpoints[old.ID] = old
		if err := tx.PutState(s); err != nil {
			return err
		}
		if err := tx.PutState(fork); err != nil {
			return err
		}
		return tx.Pin(s, copy, old)
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DiscardWorkspace(ctx, admin, state.ID, old.ID); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("fork protection: %v", err)
	}
	delete(fork.Checkpoints, old.ID)
	if err := db.ProtocolTransaction(ctx, func(tx lineage.Transaction) error { return tx.PutState(fork) }); err != nil {
		t.Fatal(err)
	}
	if err := svc.DiscardWorkspace(ctx, admin, state.ID, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Apply(ctx, actor, lineage.Request{Version: lineage.Version, Runtime: rt, LineageID: state.ID, Action: "checkpoint.discarded", CheckpointID: old.ID, RequestID: "discard-old"}); err != nil {
		t.Fatal(err)
	}
	if err := db.PruneUnreferenced(ctx, func(hash string) error { return fmt.Errorf("reclaimed shared object %s", hash) }); err != nil {
		t.Fatal(err)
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
