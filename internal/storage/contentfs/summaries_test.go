package contentfs_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/storage/contentfs"
)

func TestSummaryCASStoresByContentHash(t *testing.T) {
	ctx := context.Background()
	store := contentfs.NewSummaryStore(t.TempDir())
	body := []byte("## 主要请求和意图\n测试摘要正文。\n")

	digest, err := store.PutSummary(ctx, body)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if !handoff.ValidSHA256(digest.SHA256) {
		t.Fatalf("digest = %q", digest.SHA256)
	}
	if digest.Bytes != int64(len(body)) {
		t.Fatalf("bytes = %d, want %d", digest.Bytes, len(body))
	}

	got, err := store.GetSummary(ctx, digest.SHA256)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("read = %q", got)
	}

	again, err := store.PutSummary(ctx, body)
	if err != nil {
		t.Fatalf("put again: %v", err)
	}
	if again != digest {
		t.Fatalf("dedupe digest = %+v, want %+v", again, digest)
	}

	other, err := store.PutSummary(ctx, []byte("另一份摘要"))
	if err != nil {
		t.Fatalf("put other: %v", err)
	}
	if other.SHA256 == digest.SHA256 {
		t.Fatal("different bodies share a digest")
	}
	if _, err := store.GetSummary(ctx, other.SHA256); err != nil {
		t.Fatalf("get other: %v", err)
	}
}

func TestSummaryCASDeletesByDigest(t *testing.T) {
	ctx := context.Background()
	store := contentfs.NewSummaryStore(t.TempDir())
	body := []byte("## 主要请求和意图\n目标")
	digest, err := store.PutSummary(ctx, body)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSummary(ctx, digest.SHA256); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := store.GetSummary(ctx, digest.SHA256); !errors.Is(err, handoff.ErrSummaryNotFound) {
		t.Fatalf("get after delete = %v", err)
	}
	// Cleanup must be idempotent.
	if err := store.DeleteSummary(ctx, digest.SHA256); err != nil {
		t.Fatalf("repeat delete: %v", err)
	}
	if err := store.DeleteSummary(ctx, "../escape"); !errors.Is(err, handoff.ErrSummaryInvalidDigest) {
		t.Fatalf("invalid digest err = %v", err)
	}
}

func TestSummaryCASRejectsMissingAndInvalidDigests(t *testing.T) {
	ctx := context.Background()
	store := contentfs.NewSummaryStore(t.TempDir())

	if _, err := store.GetSummary(ctx, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"); !errors.Is(err, handoff.ErrSummaryNotFound) {
		t.Fatalf("missing err = %v", err)
	}
	if _, err := store.GetSummary(ctx, "../escape"); !errors.Is(err, handoff.ErrSummaryInvalidDigest) {
		t.Fatalf("invalid digest err = %v", err)
	}
	if _, err := store.GetSummary(ctx, ""); !errors.Is(err, handoff.ErrSummaryInvalidDigest) {
		t.Fatalf("empty digest err = %v", err)
	}
}
