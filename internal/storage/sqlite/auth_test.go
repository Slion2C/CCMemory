package sqlite

import (
	"context"
	"testing"
	"time"

	auth "agentrepo/internal/auth"
)

func TestAuthSessionRoundTripExpiryAndRevoke(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	expires := time.Now().Add(time.Hour).UTC()
	err := s.InsertAuthSession(ctx, auth.NewAuthSession{
		ID:           "sess-1",
		TokenHash:    auth.HashToken("ars_example"),
		Label:        "管理员",
		Admin:        true,
		AllowedRepos: []string{"*"},
		Kind:         auth.KindBrowser,
		CreatedAt:    time.Now().Add(-time.Minute).UTC(),
		ExpiresAt:    expires,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.FindAuthSession(ctx, auth.HashToken("ars_example"), time.Now())
	if err != nil || !ok || !got.Admin || len(got.AllowedRepos) != 1 || got.AllowedRepos[0] != "*" {
		t.Fatalf("session = %+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, err := s.FindAuthSession(ctx, auth.HashToken("ars_example"), expires.Add(time.Second)); err != nil || ok {
		t.Fatalf("expired session was returned: ok=%v err=%v", ok, err)
	}

	past := time.Now().Add(-time.Minute)
	if err := s.InsertAuthSession(ctx, auth.NewAuthSession{
		ID: "sess-old", TokenHash: auth.HashToken("ars_old"), Label: "过期",
		Kind: auth.KindBrowser, Admin: true, CreatedAt: past.Add(-time.Minute),
		AllowedRepos: []string{"*"}, ExpiresAt: past,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.FindAuthSession(ctx, auth.HashToken("ars_old"), time.Now()); err != nil || ok {
		t.Fatalf("already expired session was returned: ok=%v err=%v", ok, err)
	}

	if err := s.RevokeAuthSession(ctx, auth.HashToken("ars_example")); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.FindAuthSession(ctx, auth.HashToken("ars_example"), time.Now()); err != nil || ok {
		t.Fatalf("revoked session was returned: ok=%v err=%v", ok, err)
	}
	if err := s.RevokeAuthSession(ctx, auth.HashToken("missing")); err != nil {
		t.Fatal(err)
	}
}

func TestAuthSchemaAndLocalDeviceDefault(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, table := range []string{"pairing_tokens", "auth_sessions"} {
		if err := s.write.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(new(int)); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
	}
	var status string
	if err := s.write.QueryRowContext(ctx, `SELECT status FROM devices WHERE id = ?`, s.DeviceID()).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("local device status = %s", status)
	}
	if _, _, err := s.FindAuthSession(ctx, "", time.Now()); err != nil {
		t.Fatal(err)
	}
}
