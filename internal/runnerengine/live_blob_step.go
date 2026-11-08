package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// prepareFrozenBlob hashes PRIVATE immutable CAS content in the I/O pool,
// never on the network owner. The opaque SDK seal cannot be reconstructed from
// cursor JSON and is not a shortcut for any mutable native-source prefix.
func (l *LiveSync) prepareFrozenBlob(ctx context.Context, path, digest string, size int64) (*hubclient.FrozenBlobProof, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(struct {
		Path, Digest   string
		Size, Modified int64
	}{path, digest, size, info.ModTime().UnixNano()})
	sum := sha256.Sum256(raw)
	value, err := l.prepare(ctx, "blob/hash/"+path, hex.EncodeToString(sum[:]), func(job context.Context) (any, error) { return hubclient.PrepareFrozenBlob(job, path, digest, size) })
	if err != nil {
		return nil, err
	}
	proof, ok := value.(*hubclient.FrozenBlobProof)
	if !ok || proof == nil {
		return nil, hubclient.ErrBlobProofInvalid
	}
	return proof, nil
}

// A cursor belongs to content and authorization scope, not just a pathname:
// projection pending paths are reused for later batches. Frozen CAS objects
// already have SHA-256 basenames; mutable/small envelope paths are hashed here.
func (b *LiveBlobStore) stepCursorPath(kind, digest string) string {
	raw, _ := json.Marshal([]string{b.Client.LineageID, b.Client.CopyID, b.Client.Project, b.SessionKey, kind, digest})
	h := sha256.Sum256(raw)
	return filepath.Join(b.cursorDir, hex.EncodeToString(h[:])+".json")
}

func (b *LiveBlobStore) putFileStep(ctx context.Context, kind, path string) (string, error) {
	// A cancelled unit performs no local or network I/O at all.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("stepped live upload requires a regular frozen object")
	}
	digest := filepath.Base(path)
	if !lineage.ValidHash(digest) {
		digest, err = livesync.FileDigest(path)
		if err != nil {
			return "", err
		}
	}
	meta, err := b.PlanMeta(kind, info.Size())
	var capacity *livesync.BudgetCapacityError
	if errors.As(err, &capacity) {
		// With one request per step, init, a part and complete may use
		// different windows. The actual server part is still checked below.
		meta, err = b.DedupeProbeMeta(kind, info.Size())
	}
	if err != nil {
		return "", err
	}
	cursorPath := b.stepCursorPath(kind, digest)
	var cursor hubclient.BlobUploadCursor
	raw, err := os.ReadFile(cursorPath)
	if err == nil {
		if err := json.Unmarshal(raw, &cursor); err != nil {
			return "", fmt.Errorf("live blob cursor corrupt: %w", err)
		}
		if cursor.Version == 0 {
			return "", hubclient.ErrBlobCursorInvalid
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	client := *b.Client
	priorPlan := client.OnUploadPlan
	client.OnUploadPlan = func(initBytes, maxUnsent int64) error {
		// No re-init is needed between parts. Capacity is therefore per
		// request, not the former init+part+complete aggregate reservation.
		if maxUnsent > b.Capacity {
			return &livesync.BudgetCapacityError{Requested: maxUnsent, Limit: b.Capacity}
		}
		if priorPlan != nil {
			return priorPlan(initBytes, maxUnsent)
		}
		return nil
	}
	// Validate persisted bindings even for a done cursor before trusting its
	// ACK. The preview performs no network I/O and allocates no part buffer.
	preview, err := client.NextStepRequest(digest, info.Size(), meta, cursor)
	if err != nil {
		return "", err
	}
	if preview.BodyBytes > b.Capacity {
		return "", &livesync.BudgetCapacityError{Requested: preview.BodyBytes, Limit: b.Capacity}
	}
	// A throttled cursor waits here, before the seal hash, the charge and the
	// request. A record that cannot be trusted stops the object instead.
	retryPath := liveBlobRetryPath(cursorPath)
	retry, pending, err := loadLiveBlobRetry(retryPath, digest)
	if err != nil {
		return "", err
	}
	now := b.now()
	sends := preview.Kind == hubclient.BlobStepInit || preview.Kind == hubclient.BlobStepPart || preview.Kind == hubclient.BlobStepComplete
	if pending && sends && now.Before(retry.NotBefore) {
		// The wait is an operator-visible refusal, not a silent yield. Nothing is
		// charged, hashed or sent.
		return "", &hubclient.BlobThrottleError{RetryAfter: retry.NotBefore.Sub(now)}
	}
	if preview.Kind == hubclient.BlobStepInit && b.prepareFile != nil {
		proof, err := b.prepareFile(ctx, path, digest, info.Size())
		if err != nil {
			return "", err
		}
		client.PreparedFile = proof
	}
	next, done, stepErr := client.UploadStep(ctx, path, digest, info.Size(), meta, cursor)
	if next.Version == 0 {
		if stepErr != nil {
			return "", stepErr
		}
		return "", hubclient.ErrBlobCursorInvalid
	}
	saved, err := json.Marshal(next)
	if err != nil {
		return "", err
	}
	if !bytesEqualBlobCursor(raw, saved) {
		if err := os.MkdirAll(b.cursorDir, 0700); err != nil {
			return "", err
		}
		if err := atomicfile.Write(cursorPath, saved); err != nil {
			return "", err
		}
	}
	var throttled *hubclient.BlobThrottleError
	if errors.As(stepErr, &throttled) {
		// The Hub refused the request and stored nothing, so the cursor above is
		// unchanged. Record when this cursor may try again. No abort, reset,
		// ledger change or task change follows from a quota refusal.
		rec := liveBlobRetry{Version: liveBlobRetryVersion, Digest: digest, Attempts: retry.Attempts + 1}
		delay := liveBlobBackoff(rec.Attempts, throttled.RetryAfter)
		rec.NotBefore = now.Add(delay).UTC()
		if err := saveLiveBlobRetry(retryPath, rec); err != nil {
			return "", err
		}
		return "", &hubclient.BlobThrottleError{RetryAfter: delay}
	}
	if stepErr == nil && pending {
		// A successful request ends the wait. The cursor and the publish request
		// are untouched.
		if err := clearLiveBlobRetry(retryPath); err != nil {
			return "", err
		}
	}
	if stepErr != nil {
		if errors.Is(stepErr, hubclient.ErrBlobUploadStale) {
			// Only the upload cursor resets. The parent frozen candidate and
			// publish request retain their IDs and immutable content.
			return "", errUnitYield
		}
		return "", stepErr
	}
	if !done {
		return "", errUnitYield
	}
	return digest, nil
}

func bytesEqualBlobCursor(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
