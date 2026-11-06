package runnerengine

import (
	"context"
	"io"
)

// copyCanonicalBytes keeps prefix proofs on the same open source handle while
// observing cancellation between copy chunks. Wrapping src also prevents an
// io.WriterTo fast path from bypassing the context check on a large prefix.
func copyCanonicalBytes(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	return io.Copy(dst, canonicalContextReader{ctx: ctx, src: src})
}

type canonicalContextReader struct {
	ctx context.Context
	src io.Reader
}

func (r canonicalContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}
