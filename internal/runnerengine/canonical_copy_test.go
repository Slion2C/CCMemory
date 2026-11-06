package runnerengine

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"
)

type cancelingCanonicalSource struct {
	src    *strings.Reader
	cancel context.CancelFunc
	reads  int
}

func (r *cancelingCanonicalSource) Read(p []byte) (int, error) {
	r.reads++
	n, err := r.src.Read(p)
	r.cancel()
	return n, err
}

func (r *cancelingCanonicalSource) WriteTo(io.Writer) (int64, error) {
	panic("copy must not bypass cancellation through WriterTo")
}

func TestCanonicalCopyStopsBetweenChunks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := &cancelingCanonicalSource{src: strings.NewReader(strings.Repeat("x", 1<<20)), cancel: cancel}
	n, err := copyCanonicalBytes(ctx, sha256.New(), source)
	if !errors.Is(err, context.Canceled) || source.reads != 1 || n <= 0 || n >= 1<<20 {
		t.Fatalf("copy did not stop between chunks: n=%d reads=%d err=%v", n, source.reads, err)
	}
}

func TestCanonicalCopyCanceledBeforeRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := &cancelingCanonicalSource{src: strings.NewReader("unread bytes"), cancel: cancel}
	n, err := copyCanonicalBytes(ctx, sha256.New(), source)
	if !errors.Is(err, context.Canceled) || n != 0 || source.reads != 0 {
		t.Fatalf("canceled copy read source: n=%d reads=%d err=%v", n, source.reads, err)
	}
}

func TestCanonicalCopyKeepsExactBytes(t *testing.T) {
	const text = "native prefix\nwith complete records\n"
	h := sha256.New()
	n, err := copyCanonicalBytes(context.Background(), h, strings.NewReader(text))
	want := sha256.Sum256([]byte(text))
	if err != nil || n != int64(len(text)) || string(h.Sum(nil)) != string(want[:]) {
		t.Fatalf("copy changed the prefix: bytes=%d err=%v", n, err)
	}
}
