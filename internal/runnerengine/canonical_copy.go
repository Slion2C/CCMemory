package runnerengine

import (
	"agentrepo/internal/platform/safefs"
	"context"
	"io"
)

// copyCanonicalBytes keeps prefix proofs on the same open source handle while
// observing cancellation between copy chunks. Wrapping src also prevents an
// io.WriterTo fast path from bypassing the context check on a large prefix.
func copyCanonicalBytes(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	return io.Copy(dst, safefs.NewContextReader(ctx, src))
}
