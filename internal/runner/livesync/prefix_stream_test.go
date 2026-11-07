package livesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"runtime"
	"slices"
	"testing"
)

// patternSource is a ReaderAt whose bytes are computed on demand, so tests can
// model multi-gigabyte sources without allocating them.
type patternSource struct{ size int64 }

func patternByte(i int64) byte { return byte((i*131 + i>>13) ^ i>>7) }

// ReadAt follows io.ReaderAt. A read that reaches the end returns io.EOF with
// the bytes it read, as well as a short read.
func (p patternSource) ReadAt(b []byte, off int64) (int, error) {
	if off >= p.size {
		return 0, io.EOF
	}
	n := min(int64(len(b)), p.size-off)
	for i := range n {
		b[i] = patternByte(off + i)
	}
	if n < int64(len(b)) || off+n == p.size {
		return int(n), io.EOF
	}
	return int(n), nil
}

// countingSource records every ReadAt call and fails the test on re-reads or gaps.
type countingSource struct {
	t       *testing.T
	src     io.ReaderAt
	calls   int
	bytes   int64
	maxReq  int
	nextOff int64
	onCall  func(call int)
}

func (c *countingSource) ReadAt(b []byte, off int64) (int, error) {
	c.calls++
	if off != c.nextOff {
		c.t.Errorf("ReadAt at %d, want %d: bytes are re-read or skipped", off, c.nextOff)
	}
	c.maxReq = max(c.maxReq, len(b))
	if c.onCall != nil {
		c.onCall(c.calls)
	}
	n, err := c.src.ReadAt(b, off)
	c.nextOff = off + int64(n)
	c.bytes += int64(n)
	return n, err
}

// wantPrefix hashes bytes [0, cut) of patternSource with crypto/sha256 directly,
// without going through ReadAt.
func wantPrefix(t *testing.T, cut int64) PrefixProof {
	t.Helper()
	h := sha256.New()
	chunk := make([]byte, 64<<10)
	for off := int64(0); off < cut; {
		n := min(int64(len(chunk)), cut-off)
		for i := range n {
			chunk[i] = patternByte(off + i)
		}
		h.Write(chunk[:n])
		off += n
	}
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return PrefixProof{SHA256: hex.EncodeToString(h.Sum(nil)), Hasher: state}
}

func TestMultiPrefixDigestMatchesSHA256AtCuts(t *testing.T) {
	const size = 3<<20 + 77
	src := patternSource{size: size}
	cuts := []int64{size, 1<<20 + 1, 0, 1<<20 - 1, 1 << 20, 1 << 20, 2 << 20, 1, size}
	got, err := MultiPrefixDigest(context.Background(), src, cuts)
	if err != nil {
		t.Fatal(err)
	}
	unique := slices.Compact(slices.Sorted(slices.Values(cuts)))
	if len(got) != len(unique) {
		t.Fatalf("got %d proofs, want %d distinct cuts", len(got), len(unique))
	}
	full := wantPrefix(t, size)
	for _, cut := range unique {
		p, ok := got[cut]
		if !ok {
			t.Fatalf("no proof for cut %d", cut)
		}
		want := wantPrefix(t, cut)
		if p.SHA256 != want.SHA256 || !bytes.Equal(p.Hasher, want.Hasher) {
			t.Errorf("cut %d: proof differs from independent SHA-256", cut)
		}
		// The saved state must be a true resume point: hashing the rest of src
		// from cut must reproduce the digest of the whole source.
		h := sha256.New()
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(p.Hasher); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(h, io.NewSectionReader(src, cut, size-cut)); err != nil {
			t.Fatal(err)
		}
		if resumed := hex.EncodeToString(h.Sum(nil)); resumed != full.SHA256 {
			t.Errorf("cut %d: resumed digest %s, want %s", cut, resumed, full.SHA256)
		}
	}
}

func TestMultiPrefixDigestZeroAndEmptyCuts(t *testing.T) {
	src := &countingSource{t: t, src: patternSource{size: 1 << 20}}
	got, err := MultiPrefixDigest(context.Background(), src, []int64{0, 0})
	if err != nil {
		t.Fatal(err)
	}
	want := wantPrefix(t, 0)
	if len(got) != 1 || got[0].SHA256 != want.SHA256 || !bytes.Equal(got[0].Hasher, want.Hasher) {
		t.Errorf("zero cut: got %+v, want the empty-input proof", got[0])
	}
	if src.calls != 0 {
		t.Errorf("zero cut issued %d reads, want 0", src.calls)
	}
	got, err = MultiPrefixDigest(context.Background(), src, nil)
	if err != nil || got == nil || len(got) != 0 || src.calls != 0 {
		t.Errorf("nil cuts: map nil=%v, len %d, err %v, reads %d", got == nil, len(got), err, src.calls)
	}
}

func TestMultiPrefixDigestReadsEachByteOnceWithBoundedBuffer(t *testing.T) {
	const size = 8 << 20
	src := &countingSource{t: t, src: patternSource{size: size}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := MultiPrefixDigest(context.Background(), src, []int64{1<<20 + 3, size})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if src.bytes != size {
		t.Errorf("read %d bytes, want the %d source bytes exactly once", src.bytes, size)
	}
	if src.maxReq > 1<<20 {
		t.Errorf("largest read %d bytes, want <= 1 MiB", src.maxReq)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 2<<20 {
		t.Errorf("allocated %d bytes for an 8 MiB source, want <= 2 MiB", alloc)
	}
	if want := wantPrefix(t, size); got[size].SHA256 != want.SHA256 {
		t.Errorf("full digest %s, want %s", got[size].SHA256, want.SHA256)
	}
}

func TestMultiPrefixDigestEOFAndShortSource(t *testing.T) {
	const size = 1<<20 + 5
	src := patternSource{size: size}
	cases := []struct {
		name string
		cuts []int64
		want error
	}{
		{"cut at exact EOF", []int64{1 << 20, size}, nil},
		{"cut one byte past EOF", []int64{size + 1}, ErrPrefixShort},
		{"valid cut does not rescue short cut", []int64{1 << 20, size + 1}, ErrPrefixShort},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MultiPrefixDigest(context.Background(), src, tc.cuts)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if err != nil && got != nil {
				t.Fatalf("returned a partial map with %d proofs", len(got))
			}
			if err == nil {
				if want := wantPrefix(t, size); got[size].SHA256 != want.SHA256 {
					t.Errorf("EOF cut digest %s, want %s", got[size].SHA256, want.SHA256)
				}
			}
		})
	}
}

func TestMultiPrefixDigestCancellation(t *testing.T) {
	t.Run("canceled before first read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		src := &countingSource{t: t, src: patternSource{size: 4 << 20}}
		got, err := MultiPrefixDigest(ctx, src, []int64{4 << 20})
		if !errors.Is(err, context.Canceled) || got != nil || src.calls != 0 {
			t.Fatalf("map nil=%v, err %v, reads %d; want nil map, context.Canceled, 0 reads", got == nil, err, src.calls)
		}
	})
	t.Run("canceled during read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		src := &countingSource{t: t, src: patternSource{size: 4 << 20}, onCall: func(call int) {
			if call == 2 {
				cancel()
			}
		}}
		got, err := MultiPrefixDigest(ctx, src, []int64{4 << 20})
		if !errors.Is(err, context.Canceled) || got != nil || src.calls != 2 {
			t.Fatalf("map nil=%v, err %v, reads %d; want nil map, context.Canceled, 2 reads", got == nil, err, src.calls)
		}
	})
}

func TestMultiPrefixDigestRejectsInvalidCuts(t *testing.T) {
	cases := []struct {
		name string
		cuts []int64
		want error
	}{
		{"negative", []int64{0, -1}, ErrPrefixInvalid},
		{"min int64", []int64{math.MinInt64}, ErrPrefixInvalid},
		{"just above 8 GiB", []int64{multiPrefixMaxCut + 1}, ErrPrefixTooLarge},
		{"valid cut before oversize", []int64{1 << 20, 9 << 30}, ErrPrefixTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := &countingSource{t: t, src: patternSource{size: 16 << 20}}
			got, err := MultiPrefixDigest(context.Background(), src, tc.cuts)
			if !errors.Is(err, tc.want) || got != nil || src.calls != 0 {
				t.Fatalf("map nil=%v, err %v, reads %d; want %v, nil map, 0 reads", got == nil, err, src.calls, tc.want)
			}
		})
	}
	if err := checkPrefixCut(multiPrefixMaxCut); err != nil {
		t.Errorf("cut at 8 GiB rejected: %v", err)
	}
}
