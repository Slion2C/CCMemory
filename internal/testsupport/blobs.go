package testsupport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"

	content "agentrepo/internal/content"
	"agentrepo/internal/storage/contentfs"
)

func BlobSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func PutAllParts(t *testing.T, b *content.Blobs, state content.UploadState, caller content.BlobCaller, data []byte) {
	t.Helper()
	for n := 1; n <= state.PartCount; n++ {
		start := int64(n-1) * state.PartSize
		end := min(start+state.PartSize, int64(len(data)))
		chunk := data[start:end]
		if _, err := b.PutPart(context.Background(), state.UploadID, caller, n, BlobSHA(chunk), bytes.NewReader(chunk)); err != nil {
			t.Fatalf("put part %d: %v", n, err)
		}
	}
}

func UploadBlob(t *testing.T, b *content.Blobs, spec content.BlobSpec, caller content.BlobCaller, data []byte) content.CompleteResult {
	t.Helper()
	ctx := context.Background()
	state, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	if state.Deduplicated {
		return content.CompleteResult{Deduplicated: true}
	}
	PutAllParts(t, b, state, caller, data)
	result, err := b.Complete(ctx, state.UploadID, caller)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	return result
}

func ObjectPath(dir, digest string) string {
	return filepath.Join(contentfs.ObjectsDir(dir), digest[:2], digest)
}

func UploadDir(dir, id string) string { return filepath.Join(contentfs.UploadsDir(dir), id) }
