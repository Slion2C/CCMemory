package runnerengine

import (
	"fmt"
	"strings"

	"agentrepo/internal/content"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/transport/hubclient"
)

const LiveBlobPartTarget int64 = 64 << 10

// PlanMeta is shared with projection's prepublication reservation estimate, so
// the estimated init body has the same part-size digits as the actual request.
func (b *LiveBlobStore) PlanMeta(kind string, size int64) (hubclient.BlobMeta, error) {
	meta := hubclient.BlobMeta{Project: b.Client.Project, SessionKey: b.SessionKey, Kind: kind}
	part, err := PlanLiveBlobPartSize(size, b.Capacity, meta)
	if err != nil {
		return meta, err
	}
	meta.PartSize = part
	return meta, nil
}

// DedupeProbeMeta is deliberately weaker than PlanMeta: only an init request
// may fit, because a completed CAS object needs no parts or completion request.
// A non-dedupe response is still checked by OnUploadPlan before any part is read.
func (b *LiveBlobStore) DedupeProbeMeta(kind string, size int64) (hubclient.BlobMeta, error) {
	meta := hubclient.BlobMeta{Project: b.Client.Project, SessionKey: b.SessionKey, Kind: kind}
	part, err := MinimumLiveBlobPart(size)
	if err != nil {
		return meta, err
	}
	meta.PartSize = part
	init, err := meta.InitRequestSize(strings.Repeat("0", 64), size)
	if err != nil {
		return meta, err
	}
	if init > b.Capacity {
		return meta, &livesync.BudgetCapacityError{Requested: init, Limit: b.Capacity}
	}
	return meta, nil
}

func MinimumLiveBlobPart(size int64) (int64, error) {
	if size < 0 || size > content.MaxObjectSize {
		return 0, fmt.Errorf("invalid live blob size")
	}
	if size == 0 {
		return 1, nil
	}
	// Avoid size+MaxParts-1 overflow, and honor the Hub's part-count limit.
	return (size-1)/int64(content.MaxParts) + 1, nil
}

// PlanLiveBlobPartSize chooses a transport hint for a NEW upload. Reused upload
// state still owns its actual part size and offsets; BlobClient must obey it.
// Each fresh budget window must fit the exact init body, at least one part and
// the two-byte completion body. A large object may then resume across windows.
func PlanLiveBlobPartSize(size, capacity int64, meta hubclient.BlobMeta) (int64, error) {
	if capacity < 0 {
		return 0, fmt.Errorf("invalid live blob budget capacity")
	}
	minimum, err := MinimumLiveBlobPart(size)
	if err != nil {
		return 0, err
	}
	target := max(minimum, min(LiveBlobPartTarget, capacity/4))
	cost := func(part int64) (int64, error) {
		candidate := meta
		candidate.PartSize = part
		// A SHA-256 hex digest always has this width and needs no JSON escaping.
		// Thus this computes the exact init JSON size without opening/hashing data.
		init, err := candidate.InitRequestSize(strings.Repeat("0", 64), size)
		if err != nil {
			return 0, err
		}
		return init + min(part, size) + 2, nil
	}
	minCost, err := cost(minimum)
	if err != nil {
		return 0, err
	}
	if minCost > capacity {
		return 0, &livesync.BudgetCapacityError{Requested: minCost, Limit: capacity}
	}
	targetCost, err := cost(target)
	if err != nil {
		return 0, err
	}
	if targetCost <= capacity {
		return target, nil
	}
	// Very long escaped metadata can use most of the capacity. Search only below
	// the soft target and never below the minimum required by content.MaxParts.
	best := minimum
	low, high := minimum+1, target-1
	for low <= high {
		mid := low + (high-low)/2
		required, err := cost(mid)
		if err != nil {
			return 0, err
		}
		if required <= capacity {
			best = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best, nil
}
