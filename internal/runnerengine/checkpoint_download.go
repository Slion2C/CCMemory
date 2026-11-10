package runnerengine

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/transport/hubclient"
)

// Reuse verified content-addressed objects between restores. Staging remains
// temporary; an unchanged native object is not downloaded for every new Run.
func CachedCheckpointDownload(dataDir string, client *hubclient.BlobClient) func(context.Context, string, string) error {
	return func(ctx context.Context, digest, dest string) error {
		raw, err := hex.DecodeString(digest)
		if err != nil || len(raw) != 32 {
			return fmt.Errorf("无效的检查点对象摘要")
		}
		cache := filepath.Join(dataDir, "runner", "checkpoint-objects", digest)
		if sum, err := livesync.FileDigest(cache); err != nil || sum != digest {
			if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
				return err
			}
			if err := client.Download(ctx, digest, cache); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		src, err := os.Open(cache)
		if err != nil {
			return err
		}
		defer src.Close()
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		dst, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(dst, src)
		closeErr := dst.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
}
