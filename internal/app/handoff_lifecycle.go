package app

import (
	"context"
	"fmt"

	"agentrepo/internal/handoff"
)

// handoffSummaryReferenceStore is the narrow storage read the cleaner needs.
// The concrete store is sqlite.Store; the interface keeps the cleanup logic
// testable without a database.
type handoffSummaryReferenceStore interface {
	HandoffSummaryReferenced(ctx context.Context, digest string) (bool, error)
}

// handoffSummaryCleaner deletes summary CAS bodies after their handoff rows
// were cascaded away with a source or target lineage. A digest still used by a
// remaining handoff is kept: summary storage is content-addressed and
// deduplicated, so deleting it would break an unrelated handoff.
type handoffSummaryCleaner struct {
	store handoffSummaryReferenceStore
	cas   handoff.SummaryDeleter
}

func (c handoffSummaryCleaner) DeleteSummaries(ctx context.Context, digests []string) error {
	for _, digest := range digests {
		// A legacy or corrupted row must not block deleting the session; there
		// is no CAS object to remove for an invalid digest.
		if !handoff.ValidSHA256(digest) {
			continue
		}
		referenced, err := c.store.HandoffSummaryReferenced(ctx, digest)
		if err != nil {
			return err
		}
		if referenced {
			continue
		}
		if err := c.cas.DeleteSummary(ctx, digest); err != nil {
			return fmt.Errorf("无法清理交接摘要 %s：%w", handoff.ShortHash(digest), err)
		}
	}
	return nil
}
