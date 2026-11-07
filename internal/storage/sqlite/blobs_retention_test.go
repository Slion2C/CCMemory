package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	content "agentrepo/internal/content"
)

// retentionUpload declares one pending upload. The hash is distinct per id.
func retentionUpload(id string, owner string, size int64) content.BlobUpload {
	return content.BlobUpload{
		UploadID:      id,
		SHA256:        strings.Repeat(id[:1], 64),
		Size:          size,
		PartSize:      4,
		OwnerDeviceID: owner,
		RepoKey:       "local:/work/" + owner,
		Project:       "/work/" + owner,
		SessionKey:    "key-a",
		Kind:          "generic",
	}
}

func TestAdmitReusesAndRenewsWithoutQuota(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	policy := content.DefaultUploadPolicy()
	now := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)

	req := retentionUpload("a", "dev-a", 10)
	req.CreatedAt = now
	first, reused, err := s.AdmitBlobUpload(ctx, req, now, policy)
	if err != nil || reused {
		t.Fatalf("first admit = %+v reused=%v err=%v", first, reused, err)
	}
	if !first.ExpiresAt.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("first expiry = %s", first.ExpiresAt)
	}

	// A resume an hour later ignores the requested part size and the new id,
	// keeps the original row, and renews the idle expiry.
	later := now.Add(time.Hour)
	hint := retentionUpload("b", "dev-a", 10)
	hint.SHA256 = req.SHA256
	hint.PartSize = 8
	hint.CreatedAt = later
	second, reused, err := s.AdmitBlobUpload(ctx, hint, later, policy)
	if err != nil || !reused {
		t.Fatalf("resume admit reused=%v err=%v", reused, err)
	}
	if second.UploadID != "a" || second.PartSize != 4 {
		t.Fatalf("resume = %+v", second)
	}
	if !second.ExpiresAt.Equal(later.Add(24 * time.Hour)) {
		t.Fatalf("renewed expiry = %s", second.ExpiresAt)
	}
	loaded, ok, err := s.GetBlobUpload(ctx, "a")
	if err != nil || !ok || !loaded.ExpiresAt.Equal(later.Add(24*time.Hour)) || !loaded.CreatedAt.Equal(now) {
		t.Fatalf("stored row = %+v %v %v", loaded, ok, err)
	}
	if _, ok, _ := s.GetBlobUpload(ctx, "b"); ok {
		t.Fatal("reuse inserted a second row")
	}
}

func TestAdmitQuotaErrorsAreTyped(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	policy := content.UploadPolicy{
		IdleTTL:          24 * time.Hour,
		AbsoluteTTL:      7 * 24 * time.Hour,
		DeviceMaxBytes:   100,
		DeviceMaxUploads: 10,
		GlobalMaxBytes:   250,
	}
	admit := func(id, owner string, size int64) error {
		_, _, err := s.AdmitBlobUpload(ctx, retentionUpload(id, owner, size), now, policy)
		return err
	}
	wantScope := func(err error, scope string) {
		t.Helper()
		var quota *content.BlobQuotaError
		if !errors.Is(err, content.ErrBlobQuotaExceeded) || !errors.As(err, &quota) || quota.Scope != scope {
			t.Fatalf("err = %v, want scope %s", err, scope)
		}
	}

	if err := admit("a", "dev-a", 60); err != nil {
		t.Fatal(err)
	}
	wantScope(admit("b", "dev-a", 50), content.QuotaScopeDeviceBytes)
	if err := admit("c", "dev-a", 40); err != nil {
		t.Fatalf("exact device bytes rejected: %v", err)
	}
	if err := admit("d", "dev-b", 100); err != nil {
		t.Fatalf("other device at its cap rejected: %v", err)
	}
	// Global bytes are now 200 of 250. A 60-byte upload from a third owner is
	// over the cap, and 50 bytes reaches it exactly.
	wantScope(admit("e", "dev-c", 60), content.QuotaScopeGlobalBytes)
	if err := admit("f", "dev-c", 50); err != nil {
		t.Fatalf("exact global bytes rejected: %v", err)
	}

	// A quota rejection is not a budget or disk error and inserts no row.
	if _, ok, _ := s.GetBlobUpload(ctx, "b"); ok {
		t.Fatal("rejected admission left a row")
	}
	if _, _, err := s.AdmitBlobUpload(ctx, retentionUpload("g", "dev-d", 1), now,
		content.UploadPolicy{IdleTTL: time.Hour, AbsoluteTTL: time.Hour, DeviceMaxBytes: 0, DeviceMaxUploads: 1}); !errors.Is(err, content.ErrUploadPolicyInvalid) {
		t.Fatalf("invalid policy admitted = %v", err)
	}
}

func TestAdmitCountCapCountsOnlyUnexpiredRows(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	policy := content.DefaultUploadPolicy()
	policy.DeviceMaxUploads = 1

	if _, _, err := s.AdmitBlobUpload(ctx, retentionUpload("a", "dev-a", 4), now, policy); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AdmitBlobUpload(ctx, retentionUpload("b", "dev-a", 4), now, policy); !errors.Is(err, content.ErrBlobQuotaExceeded) {
		t.Fatalf("second pending upload = %v", err)
	}
	// Past the idle expiry, the first row no longer counts.
	later := now.Add(25 * time.Hour)
	if _, reused, err := s.AdmitBlobUpload(ctx, retentionUpload("c", "dev-a", 4), later, policy); err != nil || reused {
		t.Fatalf("expired row still counted: reused=%v err=%v", reused, err)
	}
}

func TestAdmitAbsoluteDeadlineIsNotRenewed(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	created := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	policy := content.DefaultUploadPolicy()
	policy.AbsoluteTTL = 2 * time.Hour
	policy.IdleTTL = time.Hour

	if _, _, err := s.AdmitBlobUpload(ctx, retentionUpload("a", "dev-a", 4), created, policy); err != nil {
		t.Fatal(err)
	}
	// Resumes reuse the row by content key, so each one carries the same hash.
	resume := retentionUpload("a", "dev-a", 4)
	resume.UploadID = "resume-1"

	// At +50m the idle window renews to +1h50m, below the absolute cap.
	at50 := created.Add(50 * time.Minute)
	second, reused, err := s.AdmitBlobUpload(ctx, resume, at50, policy)
	if err != nil || !reused || !second.ExpiresAt.Equal(created.Add(110*time.Minute)) {
		t.Fatalf("resume at +50m = %+v reused=%v err=%v", second, reused, err)
	}
	// At +105m the renewal would reach +2h45m, but the absolute cap holds it at +2h.
	at105 := created.Add(105 * time.Minute)
	resume.UploadID = "resume-2"
	third, reused, err := s.AdmitBlobUpload(ctx, resume, at105, policy)
	if err != nil || !reused || !third.ExpiresAt.Equal(created.Add(2*time.Hour)) {
		t.Fatalf("resume at +105m = %+v reused=%v err=%v", third, reused, err)
	}
	loaded, _, _ := s.GetBlobUpload(ctx, "a")
	if !loaded.ExpiresAt.Equal(created.Add(2 * time.Hour)) {
		t.Fatalf("stored expiry = %s", loaded.ExpiresAt)
	}
	// With a shorter absolute deadline the row is past it, so a resume must not
	// reuse it, and the admission creates a new row instead.
	shrunk := policy
	shrunk.AbsoluteTTL = time.Hour
	resume.UploadID = "resume-3"
	if fresh, reused, err := s.AdmitBlobUpload(ctx, resume, at105, shrunk); err != nil || reused || fresh.UploadID != "resume-3" {
		t.Fatalf("absolute-passed row reused: %+v reused=%v err=%v", fresh, reused, err)
	}
}

func TestRefreshBlobUploadExpiryNeverRegresses(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	up := retentionUpload("a", "dev-a", 4)
	up.CreatedAt = now
	up.ExpiresAt = now.Add(time.Hour)
	if err := s.CreateBlobUpload(ctx, up); err != nil {
		t.Fatal(err)
	}
	expiry := func() time.Time {
		t.Helper()
		loaded, ok, err := s.GetBlobUpload(ctx, "a")
		if err != nil || !ok {
			t.Fatalf("load = %v %v", ok, err)
		}
		return loaded.ExpiresAt
	}

	// A lower target never shortens the expiry.
	if err := s.RefreshBlobUploadExpiry(ctx, "a", now, now.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := expiry(); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("regressed to %s", got)
	}
	// A higher target extends it.
	if err := s.RefreshBlobUploadExpiry(ctx, "a", now, now.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := expiry(); !got.Equal(now.Add(3 * time.Hour)) {
		t.Fatalf("extend = %s", got)
	}
	// A refresh after the expiry cannot revive the row.
	if err := s.RefreshBlobUploadExpiry(ctx, "a", now.Add(4*time.Hour), now.Add(9*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := expiry(); !got.Equal(now.Add(3 * time.Hour)) {
		t.Fatalf("expired row revived to %s", got)
	}
	// The refresh does not touch the recorded part size or creation time.
	loaded, _, _ := s.GetBlobUpload(ctx, "a")
	if loaded.PartSize != 4 || !loaded.CreatedAt.Equal(now) {
		t.Fatalf("refresh changed row: %+v", loaded)
	}
}

func TestDeleteExpiredBlobUploadBoundary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	up := retentionUpload("a", "dev-a", 4)
	up.CreatedAt = now
	up.ExpiresAt = now.Add(time.Hour)
	if err := s.CreateBlobUpload(ctx, up); err != nil {
		t.Fatal(err)
	}

	if deleted, err := s.DeleteExpiredBlobUpload(ctx, "a", now.Add(59*time.Minute)); err != nil || deleted {
		t.Fatalf("delete before expiry = %v %v", deleted, err)
	}
	if _, ok, _ := s.GetBlobUpload(ctx, "a"); !ok {
		t.Fatal("unexpired row deleted")
	}
	if deleted, err := s.DeleteExpiredBlobUpload(ctx, "a", now.Add(time.Hour)); err != nil || !deleted {
		t.Fatalf("delete at expiry = %v %v", deleted, err)
	}
	if deleted, err := s.DeleteExpiredBlobUpload(ctx, "a", now.Add(2*time.Hour)); err != nil || deleted {
		t.Fatalf("second delete = %v %v", deleted, err)
	}
}

func TestPutBlobPartUsesInjectedCreatedAt(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	up := retentionUpload("a", "dev-a", 4)
	up.CreatedAt = now
	up.ExpiresAt = now.Add(time.Hour)
	if err := s.CreateBlobUpload(ctx, up); err != nil {
		t.Fatal(err)
	}
	clockTime := now.Add(7 * time.Minute)
	if err := s.PutBlobPart(ctx, content.BlobPart{UploadID: "a", PartNo: 1, SHA256: testSHA, Size: 4, CreatedAt: clockTime}); err != nil {
		t.Fatal(err)
	}
	parts, err := s.ListBlobParts(ctx, "a")
	if err != nil || len(parts) != 1 || !parts[0].CreatedAt.Equal(clockTime) {
		t.Fatalf("part created at = %+v %v", parts, err)
	}
}

func TestUploadRetentionIndexPresent(t *testing.T) {
	s := openTestStore(t)
	var n int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'blob_uploads_owner_expiry_idx'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("owner expiry index count = %d", n)
	}
}
