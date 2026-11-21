package livesync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingReaderAt counts source reads, so a test can prove a cache hit does not
// rehash the prefix.
type countingReaderAt struct {
	f     *os.File
	reads atomic.Int64
	bytes atomic.Int64
}

func (r *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.reads.Add(1)
	n, err := r.f.ReadAt(p, off)
	r.bytes.Add(int64(n))
	return n, err
}

func prefixFixture(t *testing.T, size int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := make([]byte, size)
	for i := range raw {
		raw[i] = byte('a' + i%26)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func shaHex(t *testing.T, path string, n int64) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(raw)) < n {
		t.Fatalf("fixture is %d bytes, want at least %d", len(raw), n)
	}
	sum := sha256.Sum256(raw[:n])
	return hex.EncodeToString(sum[:])
}

// P1-14: a second lookup with the same file signature must not read or rehash
// the source again.
func TestPrefixDigestCacheHitAvoidsRehash(t *testing.T) {
	path := prefixFixture(t, 4096)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	cache := NewPrefixDigestCache()
	src := &countingReaderAt{f: f}
	ctx := context.Background()

	first, err := cache.Proofs(ctx, path, src, info, []int64{1024})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := first[1024].SHA256, shaHex(t, path, 1024); got != want {
		t.Fatalf("first proof = %s, want %s", got, want)
	}
	if src.reads.Load() == 0 {
		t.Fatal("the first lookup must read the source")
	}
	reads, bytesRead := src.reads.Load(), src.bytes.Load()

	second, err := cache.Proofs(ctx, path, src, info, []int64{1024})
	if err != nil {
		t.Fatal(err)
	}
	if got := src.reads.Load(); got != reads || src.bytes.Load() != bytesRead {
		t.Fatalf("a cache hit re-read the source: reads %d -> %d, bytes %d -> %d", reads, src.reads.Load(), bytesRead, src.bytes.Load())
	}
	if second[1024].SHA256 != first[1024].SHA256 {
		t.Fatal("the cached proof changed without a file change")
	}
}

// P1-14: one append invalidates the generation, so the next lookup rehashes the
// prefix again instead of serving the old entry; the acknowleded prefix digest
// itself stays stable because appending does not change those bytes.
func TestPrefixDigestCacheAppendInvalidates(t *testing.T) {
	path := prefixFixture(t, 1024)
	cache := NewPrefixDigestCache()
	ctx := context.Background()
	before := shaHex(t, path, 1024)
	first, err := cache.ProofsForFile(ctx, path, []int64{1024}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if first[1024].SHA256 != before {
		t.Fatalf("first proof = %s, want %s", first[1024].SHA256, before)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("appended\n")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// Force a distinct mtime even on a coarse filesystem.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}

	// The opened handle carries the post-append generation, so the cache entry
	// from before must miss and read the source again.
	reopened, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	info, err := reopened.Stat()
	if err != nil {
		t.Fatal(err)
	}
	src := &countingReaderAt{f: reopened}
	second, err := cache.Proofs(ctx, path, src, info, []int64{1024, 1033})
	if err != nil {
		t.Fatal(err)
	}
	if src.reads.Load() == 0 {
		t.Fatal("an append must invalidate the cached prefix generation")
	}
	if got, want := second[1024].SHA256, before; got != want {
		t.Fatalf("append changed the acknowledged prefix proof: %s, want %s", got, want)
	}
	if got, want := second[1033].SHA256, shaHex(t, path, 1033); got != want {
		t.Fatalf("post-append proof = %s, want %s", got, want)
	}
	if got := len(second); got != 2 {
		t.Fatalf("got %d proofs, want 2", got)
	}
}

// P1-14: rewrite and truncation change the generation, so the cache never
// reports the previous content.
func TestPrefixDigestCacheRewriteAndTruncateInvalidate(t *testing.T) {
	path := prefixFixture(t, 512)
	cache := NewPrefixDigestCache()
	ctx := context.Background()
	if _, err := cache.ProofsForFile(ctx, path, []int64{512}, 1<<20); err != nil {
		t.Fatal(err)
	}

	rewritten := make([]byte, 512)
	for i := range rewritten {
		rewritten[i] = byte('A' + i%26)
	}
	if err := os.WriteFile(path, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(3 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	proofs, err := cache.ProofsForFile(ctx, path, []int64{512}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := proofs[512].SHA256, shaHex(t, path, 512); got != want {
		t.Fatalf("a same-size rewrite served a stale proof: %s, want %s", got, want)
	}

	if err := os.Truncate(path, 128); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(4 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	proofs, err = cache.ProofsForFile(ctx, path, []int64{128}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := proofs[128].SHA256, shaHex(t, path, 128); got != want {
		t.Fatalf("a truncation served a stale proof: %s, want %s", got, want)
	}
	if _, err := cache.ProofsForFile(ctx, path, []int64{512}, 1<<20); err == nil {
		t.Fatal("a cut past the truncated size must fail")
	}
}

// P1-14: a farther cut resumes from the closest cached shorter cut, so it only
// reads the bytes between the two cuts.
func TestPrefixDigestCacheExtendsFromCachedCut(t *testing.T) {
	path := prefixFixture(t, 8192)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	cache := NewPrefixDigestCache()
	src := &countingReaderAt{f: f}
	ctx := context.Background()
	if _, err := cache.Proofs(ctx, path, src, info, []int64{4096}); err != nil {
		t.Fatal(err)
	}
	afterFirst := src.bytes.Load()
	proofs, err := cache.Proofs(ctx, path, src, info, []int64{8192})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := src.bytes.Load()-afterFirst, int64(4096); got != want {
		t.Fatalf("extending 4096 -> 8192 read %d bytes, want %d", got, want)
	}
	if got, want := proofs[8192].SHA256, shaHex(t, path, 8192); got != want {
		t.Fatalf("extended proof = %s, want %s", got, want)
	}
	if cuts := cache.cachedCuts(path); len(cuts) != 2 {
		t.Fatalf("cache cut set = %v, want 4096 and 8192", cuts)
	}
}

// P1-14: concurrent lookups for one file must stay consistent and safe.
func TestPrefixDigestCacheConcurrentLookups(t *testing.T) {
	path := prefixFixture(t, 4096)
	want := shaHex(t, path, 2048)
	cache := NewPrefixDigestCache()
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			proofs, err := cache.ProofsForFile(ctx, path, []int64{2048}, 1<<20)
			if err == nil && proofs[2048].SHA256 != want {
				err = os.ErrInvalid
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent prefix lookup: %v", err)
		}
	}
}
