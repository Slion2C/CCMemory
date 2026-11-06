package sqlite

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// Every key and random byte here is synthetic. Issue runs against real SQLite. The package callback
// is a fake, and the random source is a fixed reader. No test runs an Agent, a model, a credential
// or the network.

// parentIssueAttachCode gives checkpoint cp-1 a code binding, and makes the code objects owned by
// copy-a. The issue path refuses a checkpoint without code.
func parentIssueAttachCode(sw *submitWorld) {
	sw.t.Helper()
	cp := sw.checkpoint("cp-1")
	cp.Code = &lineage.CodeBinding{
		SnapshotSHA:    strings.Repeat("1", 40),
		TreeSHA:        strings.Repeat("2", 40),
		ManifestSHA256: digestOf([]byte("code manifest")),
		BundleSHA256:   digestOf([]byte("code bundle")),
		AdapterVersion: "git-snapshot-v1",
		ExcludeRules:   "agentrepo-code-checkpoint/v1: .env*",
		CheckpointID:   "cp-1",
	}
	sw.putCheckpoint(cp)
	sw.f.putObject(cp.Code.ManifestSHA256, 10, "a", "codex:session", "code-manifest")
	sw.f.putObject(cp.Code.BundleSHA256, 11, "a", "codex:session", "code-bundle")
}

// newParentIssueWorld is the submit world with a code-bearing checkpoint that issue accepts.
func newParentIssueWorld(t *testing.T) *submitWorld {
	t.Helper()
	sw := newSubmitWorld(t)
	parentIssueAttachCode(sw)
	return sw
}

// parentIssueRequest asks for device a, the device that holds the checkpoint, with its own copy.
func parentIssueRequest(sw *submitWorld) lineage.RecoveryIssueRequest {
	return lineage.RecoveryIssueRequest{
		LineageID:      "x0",
		CheckpointID:   "cp-1",
		KeyID:          "verifier-key-1",
		ProfileID:      "profile-1",
		ProfileVersion: "v1",
		Target:         lineage.TargetRuntime{Runtime: sw.f.a, Copy: sw.f.ca, OS: "windows"},
		TargetCut:      sw.checkpoint("cp-1").NativeCut,
	}
}

// parentIssueService is the issue service over sw. A nil random reader means crypto/rand.
func (sw *submitWorld) parentIssueService(enabled bool, random io.Reader) *lineage.RecoveryService {
	opts := sw.options(enabled)
	opts.Random = random
	return lineage.NewRecoveryService(sw.f.store, opts)
}

func parentIssueTaskRows(sw *submitWorld) int {
	return sw.count(`SELECT COUNT(*) FROM protocol_recovery_challenges`)
}

// parentIssueProfile is profile version v2, v3, and so on, with the given source adapters.
func parentIssueProfile(sw *submitWorld, version string, enabled bool, adapters ...string) lineage.RecoveryProfile {
	p := sw.profile(version, enabled)
	p.SourceAdapterVersions = adapters
	return p
}

type parentIssueFailingReader struct{ err error }

func (r parentIssueFailingReader) Read([]byte) (int, error) { return 0, r.err }

// Two refusals, a disabled service and a missing callback, are ErrUnsupported. A caller that is not
// an administrator, or has no principal, is ErrForbidden. None of them reaches the callback or
// writes a task.
func TestRecoveryParentIssueRefusesDisabledUnpackagedAndNonAdmin(t *testing.T) {
	sw := newParentIssueWorld(t)
	ctx := context.Background()
	req := parentIssueRequest(sw)
	noPackage := lineage.NewRecoveryService(sw.f.store, lineage.RecoveryOptions{Enabled: true, Now: func() time.Time { return sw.now }})
	cases := []struct {
		name   string
		svc    *lineage.RecoveryService
		caller lineage.Caller
		want   error
	}{
		{"disabled service", sw.parentIssueService(false, nil), submitAdmin, lineage.ErrUnsupported},
		{"no package callback", noPackage, submitAdmin, lineage.ErrUnsupported},
		{"device caller", sw.parentIssueService(true, nil), submitDevA, lineage.ErrForbidden},
		{"admin without principal", sw.parentIssueService(true, nil), lineage.Caller{Admin: true}, lineage.ErrForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := c.svc.IssueChallenge(ctx, c.caller, req); !errors.Is(err, c.want) {
				t.Fatalf("got %v want %v", err, c.want)
			}
		})
	}
	if sw.calls != 0 || parentIssueTaskRows(sw) != 0 {
		t.Fatalf("refused issue reached the callback %d times or wrote %d tasks", sw.calls, parentIssueTaskRows(sw))
	}
}

// The nonce, the user marker and the task ID come from the server. The request type has no field
// that could carry them, and two issues never share a nonce, an ID or a marker. The returned task
// equals the stored row.
func TestRecoveryParentIssueGeneratesNonceTaskAndMarkerOnServer(t *testing.T) {
	sw := newParentIssueWorld(t)
	ctx := context.Background()
	req := parentIssueRequest(sw)
	svc := sw.parentIssueService(true, nil)

	first, err := svc.IssueChallenge(ctx, submitAdmin, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.IssueChallenge(ctx, submitAdmin, req)
	if err != nil {
		t.Fatal(err)
	}
	c := first.Challenge
	if !strings.HasPrefix(first.ID, "verify-") || len(c.Nonce) != 32 || bytes.Equal(c.Nonce, make([]byte, 32)) {
		t.Fatalf("server identity: id=%q nonce=%d bytes", first.ID, len(c.Nonce))
	}
	if c.UserMarker != "CCMEMORY_VERIFY_"+hex.EncodeToString(c.Nonce) {
		t.Fatalf("marker is not derived from the nonce: %q", c.UserMarker)
	}
	if first.ID == second.ID || bytes.Equal(c.Nonce, second.Challenge.Nonce) || c.UserMarker == second.Challenge.UserMarker {
		t.Fatal("two issues share a nonce, an ID or a marker")
	}
	if first.State != lineage.RecoveryTaskIssued || !first.CreatedAt.Equal(sw.now) || !c.IssuedAt.Equal(sw.now) || !c.ExpiresAt.Equal(sw.now.Add(15*time.Minute)) {
		t.Fatalf("issue times or state: %+v", first)
	}
	b := c.Binding
	if first.VerifierID != "verifier-1" || first.KeyID != "verifier-key-1" || first.ProfileID != "profile-1" || first.ProfileVersion != "v1" ||
		b.LineageID != "x0" || b.CheckpointID != "cp-1" || b.OriginalSessionID != "codex-session-1" ||
		b.Target.Runtime != sw.f.a || b.Target.OS != "windows" || b.TargetCut != req.TargetCut ||
		b.Agent.Name != "codex" || b.Agent.Version != "1.0.0" || b.Agent.BinarySHA256 != sw.agent {
		t.Fatalf("binding does not match the request and profile: %+v", first)
	}
	want, err := first.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	got, err := sw.stored(first.ID).Canonical()
	if err != nil || !bytes.Equal(want, got) {
		t.Fatalf("stored task differs from the returned task: %v", err)
	}
	requestType := reflect.TypeOf(req)
	for i := 0; i < requestType.NumField(); i++ {
		name := requestType.Field(i).Name
		if strings.Contains(name, "Nonce") || strings.Contains(name, "Marker") || strings.Contains(name, "Task") {
			t.Fatalf("request field %q could carry a server-generated value", name)
		}
	}
}

// Each checkpoint, key, profile, runtime and target check refuses the issue, and writes no task.
func TestRecoveryParentIssueStrongChecksRefuse(t *testing.T) {
	scopePub := syntheticKey("scope-key").Public().(ed25519.PublicKey)
	scopedKey := func(sw *submitWorld, id string, mutate func(*lineage.RecoveryTrustKey)) {
		k := sw.key(scopePub)
		k.ID = id
		mutate(&k)
		sw.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTrustKey(k) })
	}
	cases := []struct {
		name   string
		change func(sw *submitWorld, req *lineage.RecoveryIssueRequest)
		want   error
	}{
		{"checkpoint without code", func(sw *submitWorld, _ *lineage.RecoveryIssueRequest) {
			cp := sw.checkpoint("cp-1")
			cp.Code = nil
			sw.putCheckpoint(cp)
		}, lineage.ErrCheckpointLag},
		{"archived checkpoint", func(sw *submitWorld, _ *lineage.RecoveryIssueRequest) {
			cp := sw.checkpoint("cp-1")
			cp.Archived = true
			sw.putCheckpoint(cp)
		}, lineage.ErrCheckpointLag},
		{"checkpoint behind the history head", func(sw *submitWorld, _ *lineage.RecoveryIssueRequest) {
			parentMoveHistoryHead(sw)
		}, lineage.ErrCheckpointLag},
		{"copy belongs to another lineage", func(sw *submitWorld, _ *lineage.RecoveryIssueRequest) {
			sw.must(func(tx lineage.RecoveryTransaction) error {
				c := sw.f.ca
				c.LineageID = "lin-other"
				return tx.PutCopy(c)
			})
		}, lineage.ErrConflict},
		{"profile lists another adapter", func(sw *submitWorld, req *lineage.RecoveryIssueRequest) {
			sw.must(func(tx lineage.RecoveryTransaction) error {
				return tx.PutRecoveryProfile(parentIssueProfile(sw, "v2", true, "git-snapshot-v9"))
			})
			req.ProfileVersion = "v2"
		}, lineage.ErrUnsupported},
		{"profile lists a wildcard adapter", func(sw *submitWorld, req *lineage.RecoveryIssueRequest) {
			sw.must(func(tx lineage.RecoveryTransaction) error {
				return tx.PutRecoveryProfile(parentIssueProfile(sw, "v3", true, "*"))
			})
			req.ProfileVersion = "v3"
		}, lineage.ErrUnsupported},
		{"profile version disabled", func(sw *submitWorld, req *lineage.RecoveryIssueRequest) {
			sw.must(func(tx lineage.RecoveryTransaction) error {
				return tx.PutRecoveryProfile(parentIssueProfile(sw, "v4", false, "codex-adapter-1"))
			})
			req.ProfileVersion = "v4"
		}, lineage.ErrUnsupported},
		{"profile revoked", func(sw *submitWorld, _ *lineage.RecoveryIssueRequest) {
			sw.must(func(tx lineage.RecoveryTransaction) error {
				return tx.RevokeRecoveryProfile("profile-1", "v1", sw.now, "retired")
			})
		}, lineage.ErrUnsupported},
		{"key revoked", func(sw *submitWorld, _ *lineage.RecoveryIssueRequest) {
			sw.must(func(tx lineage.RecoveryTransaction) error {
				return tx.RevokeRecoveryTrustKey("verifier-key-1", sw.now, "rotated")
			})
		}, lineage.ErrUnsupported},
		{"key scope excludes the target device", func(sw *submitWorld, req *lineage.RecoveryIssueRequest) {
			scopedKey(sw, "verifier-key-2", func(k *lineage.RecoveryTrustKey) { k.TargetDeviceIDs = []string{"b"} })
			req.KeyID = "verifier-key-2"
		}, lineage.ErrForbidden},
		{"key scope excludes the lineage repo", func(sw *submitWorld, req *lineage.RecoveryIssueRequest) {
			scopedKey(sw, "verifier-key-3", func(k *lineage.RecoveryTrustKey) { k.RepoKeys = []string{"git:host/other"} })
			req.KeyID = "verifier-key-3"
		}, lineage.ErrForbidden},
		{"target runtime generation is stale", func(_ *submitWorld, req *lineage.RecoveryIssueRequest) {
			req.Target.Runtime.Generation++
		}, lineage.ErrFenced},
		{"target copy belongs to another device", func(sw *submitWorld, req *lineage.RecoveryIssueRequest) {
			req.Target.Copy = sw.f.cb
		}, lineage.ErrConflict},
		{"target OS differs from the profile", func(_ *submitWorld, req *lineage.RecoveryIssueRequest) {
			req.Target.OS = "linux"
		}, lineage.ErrConflict},
		{"TTL above one hour", func(_ *submitWorld, req *lineage.RecoveryIssueRequest) {
			req.TTL = 2 * time.Hour
		}, lineage.ErrRecoveryInvalid},
		{"negative TTL", func(_ *submitWorld, req *lineage.RecoveryIssueRequest) {
			req.TTL = -time.Second
		}, lineage.ErrRecoveryInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sw := newParentIssueWorld(t)
			req := parentIssueRequest(sw)
			c.change(sw, &req)
			if _, err := sw.parentIssueService(true, nil).IssueChallenge(context.Background(), submitAdmin, req); !errors.Is(err, c.want) {
				t.Fatalf("got %v want %v", err, c.want)
			}
			if n := parentIssueTaskRows(sw); n != 0 {
				t.Fatalf("refused issue wrote %d tasks", n)
			}
		})
	}
}

// The package facts must match the profile and the checkpoint. Each mismatch refuses the issue and
// writes no task.
func TestRecoveryParentIssueChecksCallbackFacts(t *testing.T) {
	cases := []struct {
		name   string
		change func(*lineage.RecoveryPackage)
	}{
		{"agent differs from the profile", func(p *lineage.RecoveryPackage) { p.Agent = "claude" }},
		{"session scope differs from the profile", func(p *lineage.RecoveryPackage) { p.SessionScope = "project" }},
		{"source adapter differs from the checkpoint", func(p *lineage.RecoveryPackage) { p.SourceAdapterVersion = "codex-adapter-2" }},
		{"empty original session", func(p *lineage.RecoveryPackage) { p.OriginalSessionID = "" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sw := newParentIssueWorld(t)
			sw.onPackage = func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
				p := submitPackage()
				c.change(&p)
				return p, nil
			}
			if _, err := sw.parentIssueService(true, nil).IssueChallenge(context.Background(), submitAdmin, parentIssueRequest(sw)); !errors.Is(err, lineage.ErrUnsupported) {
				t.Fatalf("got %v want ErrUnsupported", err)
			}
			if n := parentIssueTaskRows(sw); n != 0 {
				t.Fatalf("mismatched package wrote %d tasks", n)
			}
		})
	}
}

// The package callback runs with no writer transaction open. A write issued inside the callback
// completes, and the issue then succeeds.
func TestRecoveryParentIssueCallbackDoesNotHoldTheWriter(t *testing.T) {
	sw := newParentIssueWorld(t)
	sw.onPackage = func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
		done := make(chan error, 1)
		go func() {
			other := syntheticKey("parent-issue-other").Public().(ed25519.PublicKey)
			done <- sw.run(func(tx lineage.RecoveryTransaction) error {
				k := sw.key(other)
				k.ID = "verifier-key-other"
				return tx.PutRecoveryTrustKey(k)
			})
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the package callback held the writer")
		}
		return submitPackage(), nil
	}
	if task, err := sw.parentIssueService(true, nil).IssueChallenge(context.Background(), submitAdmin, parentIssueRequest(sw)); err != nil || task.State != lineage.RecoveryTaskIssued {
		t.Fatalf("issue around a nested write: %+v %v", task, err)
	}
}

// Parent state changes made by the callback, after the first snapshot, stop the issue. The callback
// can run in any order with the other writers, so the second transaction must recheck all of them.
func TestRecoveryParentIssueMutationsDuringCallbackCreateNoTask(t *testing.T) {
	cases := []struct {
		name   string
		change func(*submitWorld)
		want   error
	}{
		{"key revoked during the callback", parentRevokeKey, lineage.ErrUnsupported},
		{"profile revoked during the callback", parentRevokeProfile, lineage.ErrUnsupported},
		{"target runtime bumped during the callback", parentBumpRuntime, lineage.ErrFenced},
		{"history head moved during the callback", parentMoveHistoryHead, lineage.ErrCheckpointLag},
		{"checkpoint objects changed during the callback", parentAddObject, lineage.ErrConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sw := newParentIssueWorld(t)
			sw.onPackage = func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
				c.change(sw)
				return submitPackage(), nil
			}
			if _, err := sw.parentIssueService(true, nil).IssueChallenge(context.Background(), submitAdmin, parentIssueRequest(sw)); !errors.Is(err, c.want) {
				t.Fatalf("got %v want %v", err, c.want)
			}
			if n := parentIssueTaskRows(sw); n != 0 {
				t.Fatalf("mutated issue wrote %d tasks", n)
			}
		})
	}
}

func parentRevokeKey(sw *submitWorld) {
	sw.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryTrustKey("verifier-key-1", sw.now, "rotated")
	})
}

func parentRevokeProfile(sw *submitWorld) {
	sw.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryProfile("profile-1", "v1", sw.now, "retired")
	})
}

func parentBumpRuntime(sw *submitWorld) {
	sw.must(func(tx lineage.RecoveryTransaction) error {
		rt := sw.f.a
		rt.Generation++
		return tx.PutRuntime(rt)
	})
}

func parentMoveHistoryHead(sw *submitWorld) {
	sw.must(func(tx lineage.RecoveryTransaction) error {
		st, err := tx.RecoveryState("x0")
		if err != nil {
			return err
		}
		st.HistoryHead = lineage.Head{Offset: 1, Records: 1, Hash: digestOf([]byte("later history"))}
		return tx.PutState(st)
	})
}

func parentAddObject(sw *submitWorld) {
	cp := sw.checkpoint("cp-1")
	cp.Objects = append(cp.Objects, digestOf([]byte("late object")))
	sw.putCheckpoint(cp)
}

// A failing or short random source creates no task. The nonce is never partly used.
func TestRecoveryParentIssueRandomFailureCreatesNothing(t *testing.T) {
	boom := errors.New("entropy unavailable")
	cases := []struct {
		name string
		rng  io.Reader
		want error
	}{
		{"reader fails", parentIssueFailingReader{err: boom}, boom},
		{"reader is short", bytes.NewReader(make([]byte, 10)), io.ErrUnexpectedEOF},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sw := newParentIssueWorld(t)
			if _, err := sw.parentIssueService(true, c.rng).IssueChallenge(context.Background(), submitAdmin, parentIssueRequest(sw)); !errors.Is(err, c.want) {
				t.Fatalf("got %v want %v", err, c.want)
			}
			if n := parentIssueTaskRows(sw); n != 0 {
				t.Fatalf("random failure wrote %d tasks", n)
			}
		})
	}
}

// A repeated nonce is refused by the unique nonce index, even when the task IDs differ.
func TestRecoveryParentIssueDuplicateNonceConflicts(t *testing.T) {
	sw := newParentIssueWorld(t)
	nonce := bytes.Repeat([]byte{7}, 32)
	stream := bytes.Join([][]byte{nonce, bytes.Repeat([]byte{1}, 16), nonce, bytes.Repeat([]byte{2}, 16)}, nil)
	svc := sw.parentIssueService(true, bytes.NewReader(stream))
	req := parentIssueRequest(sw)
	if _, err := svc.IssueChallenge(context.Background(), submitAdmin, req); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssueChallenge(context.Background(), submitAdmin, req); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("repeated nonce: %v", err)
	}
	if n := parentIssueTaskRows(sw); n != 1 {
		t.Fatalf("tasks after a repeated nonce: %d", n)
	}
}

// A successful issue leaves the lineage row bytes unchanged. Issue writes only the new task.
func TestRecoveryParentIssueLeavesLineageBytesUnchanged(t *testing.T) {
	sw := newParentIssueWorld(t)
	before := rawLineageState(t, sw.f.store)
	if _, err := sw.parentIssueService(true, nil).IssueChallenge(context.Background(), submitAdmin, parentIssueRequest(sw)); err != nil {
		t.Fatal(err)
	}
	if after := rawLineageState(t, sw.f.store); after != before {
		t.Fatal("issue rewrote the lineage row")
	}
}

// The package callback sees the checkpoint label that normal reads show. A stored "verified" label
// with no trusted native proof is shown as "partial". Passing the raw label to the verifier would
// let an unbacked label reach the package check.
func TestRecoveryParentIssueCallbackSeesDemotedLabel(t *testing.T) {
	sw := newParentIssueWorld(t)
	cp := sw.checkpoint("cp-1")
	cp.Recoverability = "verified"
	sw.putCheckpoint(cp)
	var seen string
	sw.onPackage = func(_ context.Context, _ lineage.State, _ lineage.Copy, got lineage.Checkpoint) (lineage.RecoveryPackage, error) {
		seen = got.Recoverability
		return submitPackage(), nil
	}
	if _, err := sw.parentIssueService(true, nil).IssueChallenge(context.Background(), submitAdmin, parentIssueRequest(sw)); err != nil {
		t.Fatal(err)
	}
	if seen != "partial" {
		t.Fatalf("callback saw label %q, normal reads show %q", seen, "partial")
	}
}

// A callback error is not echoed in the issue error. The raw text can name a local path.
func TestRecoveryParentIssueCallbackErrorIsNotEchoed(t *testing.T) {
	sw := newParentIssueWorld(t)
	sw.onPackage = func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
		return lineage.RecoveryPackage{}, errors.New(`open E:\secret\trust.db: access denied`)
	}
	_, err := sw.parentIssueService(true, nil).IssueChallenge(context.Background(), submitAdmin, parentIssueRequest(sw))
	if err == nil {
		t.Fatal("callback error was swallowed")
	}
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "trust.db") {
		t.Fatalf("issue error echoes the callback text: %v", err)
	}
	if n := parentIssueTaskRows(sw); n != 0 {
		t.Fatalf("callback error wrote %d tasks", n)
	}
}
