package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/storage/contentfs"
)

func summaryDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

type fakeSummaryReferences struct {
	referenced map[string]bool
}

func (f fakeSummaryReferences) HandoffSummaryReferenced(_ context.Context, digest string) (bool, error) {
	return f.referenced[digest], nil
}

func newLifecycleCAS(t *testing.T) (*contentfs.SummaryStore, string) {
	t.Helper()
	store := contentfs.NewSummaryStore(t.TempDir())
	body := []byte("## 主要请求和意图\n目标")
	if _, err := store.PutSummary(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	return store, summaryDigest(body)
}

func TestHandoffSummaryCleanerDeletesUnreferencedObjects(t *testing.T) {
	ctx := context.Background()
	cas, digest := newLifecycleCAS(t)
	cleaner := handoffSummaryCleaner{
		store: fakeSummaryReferences{referenced: map[string]bool{}},
		cas:   cas,
	}
	if err := cleaner.DeleteSummaries(ctx, []string{digest}); err != nil {
		t.Fatalf("clean: %v", err)
	}
	if _, err := cas.GetSummary(ctx, digest); !errors.Is(err, handoff.ErrSummaryNotFound) {
		t.Fatalf("summary body survived cleanup: %v", err)
	}
}

func TestHandoffSummaryCleanerKeepsSharedBodies(t *testing.T) {
	ctx := context.Background()
	cas, digest := newLifecycleCAS(t)
	cleaner := handoffSummaryCleaner{
		store: fakeSummaryReferences{referenced: map[string]bool{digest: true}},
		cas:   cas,
	}
	if err := cleaner.DeleteSummaries(ctx, []string{digest}); err != nil {
		t.Fatalf("clean: %v", err)
	}
	if _, err := cas.GetSummary(ctx, digest); err != nil {
		t.Fatalf("shared summary body was deleted: %v", err)
	}
}
