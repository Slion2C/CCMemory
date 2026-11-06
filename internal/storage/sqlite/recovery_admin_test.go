package sqlite_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/sqlite"
)

var recAdminT0 = time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)

// recAdminStore opens a real SQLite file. Cleanup closes the store before TempDir removes the file.
func recAdminStore(t *testing.T) (*sqlite.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agentrepo.db")
	st, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

// recAdminService reads its clock from *now, so a test can move time between calls.
func recAdminService(st *sqlite.Store, now *time.Time) *lineage.RecoveryService {
	return lineage.NewRecoveryService(st, lineage.RecoveryOptions{Now: func() time.Time { return *now }})
}

func recAdminCaller() lineage.Caller { return lineage.Caller{Principal: "ops-1", Admin: true} }

func recAdminKey(id string, seed byte) lineage.RecoveryTrustKey {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	return lineage.RecoveryTrustKey{
		ID: id, VerifierID: "verifier-1", PublicKey: priv.Public().(ed25519.PublicKey),
		RepoKeys: []string{"repo-a"}, TargetDeviceIDs: []string{"device-a"},
	}
}

func recAdminProfile(id, version string) lineage.RecoveryProfile {
	sum := sha256.Sum256([]byte("agent-binary"))
	return lineage.RecoveryProfile{
		ID: id, Version: version, RulesVersion: "rules-1", Agent: "claude", AgentVersion: "1.0.0",
		AgentBinarySHA256: hex.EncodeToString(sum[:]), TargetOS: "windows", SessionScope: "scope-1",
		SourceAdapterVersions: []string{"adapter-1"}, Enabled: true,
	}
}

// recAdminAudit counts revocation audit rows through a second read connection.
func recAdminAudit(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM protocol_recovery_revocations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantRecErr(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

func TestRecoveryDefaultDisabledPersistsRecordsWithoutAuthority(t *testing.T) {
	st, _ := recAdminStore(t)
	ctx := context.Background()
	svc := lineage.NewRecoveryService(st, lineage.RecoveryOptions{})
	key, err := svc.RegisterTrustKey(ctx, recAdminCaller(), recAdminKey("key-1", 1))
	if err != nil {
		t.Fatal(err)
	}
	if key.CreatedAt.IsZero() {
		t.Fatal("default clock left CreatedAt unset")
	}
	if _, err := svc.RegisterProfile(ctx, recAdminCaller(), recAdminProfile("profile-1", "v1")); err != nil {
		t.Fatal(err)
	}
	keys, err := svc.TrustKeys(ctx, recAdminCaller())
	if err != nil || len(keys) != 1 || keys[0].ID != "key-1" {
		t.Fatalf("stored keys = %+v, err %v; want key-1", keys, err)
	}
	profiles, err := svc.Profiles(ctx, recAdminCaller())
	if err != nil || len(profiles) != 1 || profiles[0].ID != "profile-1" {
		t.Fatalf("stored profiles = %+v, err %v; want profile-1", profiles, err)
	}
	// Registered trust grants nothing: no accepted evidence backs the checkpoint.
	if (lineage.State{}).CanRecover(lineage.Checkpoint{Recoverability: "verified"}) {
		t.Fatal("registered key and profile made a verified checkpoint authorized")
	}
}

func TestRecoveryAdminOnlyRefusesOtherCallers(t *testing.T) {
	st, path := recAdminStore(t)
	ctx := context.Background()
	now := recAdminT0
	svc := recAdminService(st, &now)
	outsider := lineage.Caller{Principal: "user-1", Repos: []string{"*"}}
	anonymousAdmin := lineage.Caller{Admin: true}
	for _, c := range []lineage.Caller{outsider, anonymousAdmin, {}} {
		_, err := svc.RegisterTrustKey(ctx, c, recAdminKey("key-1", 1))
		wantRecErr(t, err, lineage.ErrForbidden, "register key")
		_, err = svc.RegisterProfile(ctx, c, recAdminProfile("profile-1", "v1"))
		wantRecErr(t, err, lineage.ErrForbidden, "register profile")
		_, err = svc.TrustKeys(ctx, c)
		wantRecErr(t, err, lineage.ErrForbidden, "list keys")
		_, err = svc.Profiles(ctx, c)
		wantRecErr(t, err, lineage.ErrForbidden, "list profiles")
		wantRecErr(t, svc.RevokeTrustKey(ctx, c, "key-1", "reason"), lineage.ErrForbidden, "revoke key")
		wantRecErr(t, svc.RevokeProfile(ctx, c, "profile-1", "v1", "reason"), lineage.ErrForbidden, "revoke profile")
		wantRecErr(t, svc.RevokeAcceptance(ctx, c, "acc-1", "reason"), lineage.ErrForbidden, "revoke acceptance")
	}
	keys, err := svc.TrustKeys(ctx, recAdminCaller())
	if err != nil || len(keys) != 0 {
		t.Fatalf("refused calls stored %d keys, err %v", len(keys), err)
	}
	if n := recAdminAudit(t, path); n != 0 {
		t.Fatalf("refused calls wrote %d audit rows", n)
	}
}

func TestRecoveryRegistrationKeepsFirstCreatedAt(t *testing.T) {
	st, _ := recAdminStore(t)
	ctx := context.Background()
	now := recAdminT0
	svc := recAdminService(st, &now)

	input := recAdminKey("key-1", 1)
	input.CreatedAt = time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC) // The caller's time is ignored.
	first, err := svc.RegisterTrustKey(ctx, recAdminCaller(), input)
	if err != nil {
		t.Fatal(err)
	}
	if !first.CreatedAt.Equal(recAdminT0) {
		t.Fatalf("CreatedAt = %v, want service clock %v", first.CreatedAt, recAdminT0)
	}

	now = recAdminT0.Add(time.Hour)
	again, err := svc.RegisterTrustKey(ctx, recAdminCaller(), recAdminKey("key-1", 1))
	if err != nil {
		t.Fatalf("exact repeat after clock change: %v", err)
	}
	if !again.CreatedAt.Equal(recAdminT0) {
		t.Fatalf("repeat CreatedAt = %v, want first time %v", again.CreatedAt, recAdminT0)
	}
	_, err = svc.RegisterTrustKey(ctx, recAdminCaller(), recAdminKey("key-1", 2))
	wantRecErr(t, err, lineage.ErrConflict, "different public key under the same id")
	_, err = svc.RegisterTrustKey(ctx, recAdminCaller(), recAdminKey("key-2", 1))
	wantRecErr(t, err, lineage.ErrConflict, "same public key under a new id")

	revokedInput := recAdminKey("key-3", 3)
	revokedAt := recAdminT0
	revokedInput.RevokedAt = &revokedAt
	_, err = svc.RegisterTrustKey(ctx, recAdminCaller(), revokedInput)
	wantRecErr(t, err, lineage.ErrRecoveryInvalid, "key registered as revoked")

	p, err := svc.RegisterProfile(ctx, recAdminCaller(), recAdminProfile("profile-1", "v1"))
	if err != nil {
		t.Fatal(err)
	}
	now = recAdminT0.Add(2 * time.Hour)
	p2, err := svc.RegisterProfile(ctx, recAdminCaller(), recAdminProfile("profile-1", "v1"))
	if err != nil || !p2.CreatedAt.Equal(p.CreatedAt) {
		t.Fatalf("profile repeat: CreatedAt %v, err %v; want %v", p2.CreatedAt, err, p.CreatedAt)
	}
	changed := recAdminProfile("profile-1", "v1")
	changed.AgentVersion = "2.0.0"
	_, err = svc.RegisterProfile(ctx, recAdminCaller(), changed)
	wantRecErr(t, err, lineage.ErrConflict, "changed profile content under the same version")
}

func TestRecoveryRevokeIsAuditedAndNeverRevives(t *testing.T) {
	st, path := recAdminStore(t)
	ctx := context.Background()
	admin := recAdminCaller()
	now := recAdminT0
	svc := recAdminService(st, &now)
	if _, err := svc.RegisterTrustKey(ctx, admin, recAdminKey("key-1", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterTrustKey(ctx, admin, recAdminKey("key-4", 4)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterProfile(ctx, admin, recAdminProfile("profile-1", "v1")); err != nil {
		t.Fatal(err)
	}

	revokeAt := recAdminT0.Add(time.Hour)
	now = revokeAt
	if err := svc.RevokeTrustKey(ctx, admin, "key-1", "rotated"); err != nil {
		t.Fatal(err)
	}
	keys, err := svc.TrustKeys(ctx, admin)
	if err != nil || len(keys) != 2 || keys[0].RevokedAt == nil || !keys[0].RevokedAt.Equal(revokeAt) {
		t.Fatalf("after revoke: keys %+v, err %v; want key-1 revoked at %v", keys, err, revokeAt)
	}
	if n := recAdminAudit(t, path); n != 1 {
		t.Fatalf("audit rows after first revoke = %d, want 1", n)
	}

	// A repeat changes nothing and writes no second audit row.
	now = recAdminT0.Add(2 * time.Hour)
	if err := svc.RevokeTrustKey(ctx, admin, "key-1", "again"); err != nil {
		t.Fatalf("repeat revoke: %v", err)
	}
	keys, _ = svc.TrustKeys(ctx, admin)
	if !keys[0].RevokedAt.Equal(revokeAt) {
		t.Fatalf("repeat revoke moved RevokedAt to %v", keys[0].RevokedAt)
	}
	if n := recAdminAudit(t, path); n != 1 {
		t.Fatalf("audit rows after repeat = %d, want 1", n)
	}

	// The revoked key cannot come back under its own id or under a new one.
	_, err = svc.RegisterTrustKey(ctx, admin, recAdminKey("key-1", 1))
	wantRecErr(t, err, lineage.ErrConflict, "re-register revoked key")
	_, err = svc.RegisterTrustKey(ctx, admin, recAdminKey("key-9", 1))
	wantRecErr(t, err, lineage.ErrConflict, "revoked public key under a new id")

	if err := svc.RevokeProfile(ctx, admin, "profile-1", "v1", "retired"); err != nil {
		t.Fatal(err)
	}
	if n := recAdminAudit(t, path); n != 2 {
		t.Fatalf("audit rows after profile revoke = %d, want 2", n)
	}
	_, err = svc.RegisterProfile(ctx, admin, recAdminProfile("profile-1", "v1"))
	wantRecErr(t, err, lineage.ErrConflict, "re-register revoked profile")
	wantRecErr(t, svc.RevokeProfile(ctx, admin, "missing", "v1", "retired"), lineage.ErrMissing, "revoke unknown profile")

	// Bad reasons and ids are refused before any write. key-4 is still active, so the reason is the only fault.
	for _, reason := range []string{"", "   ", "ok\r\nFORGED", "ok\x00", strings.Repeat("x", 257)} {
		err := svc.RevokeTrustKey(ctx, admin, "key-4", reason)
		wantRecErr(t, err, lineage.ErrRecoveryInvalid, "bad reason")
		if strings.Contains(err.Error(), "FORGED") {
			t.Fatalf("error echoed the rejected reason: %v", err)
		}
	}
	wantRecErr(t, svc.RevokeTrustKey(ctx, admin, "bad\nid", "rotated"), lineage.ErrRecoveryInvalid, "bad key id")
	if n := recAdminAudit(t, path); n != 2 {
		t.Fatalf("rejected revokes wrote audit rows: total %d, want 2", n)
	}
}

func TestRecoveryAcceptanceRevokeNeedsAdminAndAnExistingRow(t *testing.T) {
	st, _ := recAdminStore(t)
	ctx := context.Background()
	now := recAdminT0
	svc := recAdminService(st, &now)
	outsider := lineage.Caller{Principal: "user-1", Repos: []string{"*"}}
	wantRecErr(t, svc.RevokeAcceptance(ctx, outsider, "acc-1", "reason"), lineage.ErrForbidden, "non-admin acceptance revoke")
	wantRecErr(t, svc.RevokeAcceptance(ctx, recAdminCaller(), "acc-1", "reason"), lineage.ErrMissing, "unknown acceptance")
}
