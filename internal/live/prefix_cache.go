package livesync

import (
	"context"
	"crypto/sha256"
	"encoding"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// PrefixDigestCache memoizes verified native-prefix proofs so one append does
// not force the same acknowledged bytes to be rehashed by protocol observation,
// canonical flush and delta planning in the same pass.
//
// A proof is keyed by the file's filesystem identity, size and modification time
// as observed when the bytes were read. Those are change detectors, not content
// proofs: any append, truncation, rewrite or replacement normally changes one of
// them and misses the cache, so the bytes are hashed again. A rewrite that keeps
// both the size and the original modification time is not detected by this cache
// (the same limitation every metadata fingerprint in this package has); callers
// that need strict provenance must keep their own byte verification. Cache
// values are cloned on store and on return, so callers never share hash states.
const (
	prefixDigestCacheFiles = 64
	prefixDigestCacheCuts  = 64
)

// prefixFileEntry is one file's cached proofs plus the metadata that names the
// generation they describe.
type prefixFileEntry struct {
	info os.FileInfo
	cuts map[int64]PrefixProof
	used uint64
}

// PrefixDigestCache is safe for concurrent use. The lock only guards the maps;
// hashing runs outside it, so unrelated sources never serialize behind a large
// prefix read. Two callers that miss the same cut may both compute it; the
// recomputation is harmless and a later hit serves the stored result.
type PrefixDigestCache struct {
	mu    sync.Mutex
	files map[string]*prefixFileEntry
	seq   uint64
}

// NewPrefixDigestCache returns an empty cache. A nil *PrefixDigestCache is also
// usable: every method falls back to the uncached computation.
func NewPrefixDigestCache() *PrefixDigestCache {
	return &PrefixDigestCache{files: map[string]*prefixFileEntry{}}
}

func clonePrefixProof(p PrefixProof) PrefixProof {
	return PrefixProof{SHA256: p.SHA256, Hasher: append([]byte(nil), p.Hasher...)}
}

// samePrefixGeneration reports whether two metadata samples describe the same
// file generation: same filesystem identity, same size, same modification time.
func samePrefixGeneration(cached, current os.FileInfo) bool {
	return cached != nil && current != nil && os.SameFile(cached, current) &&
		cached.Size() == current.Size() && cached.ModTime().Equal(current.ModTime())
}

// Proofs returns one PrefixProof for each requested cut of the file that src
// reads. path names the file for cache identity and the post-read change check;
// info is the metadata src was opened with. Missing cuts are hashed from the
// closest cached shorter cut when possible, so a farther cut costs only the
// bytes between the two. On any error the cache is not updated.
func (c *PrefixDigestCache) Proofs(ctx context.Context, path string, src io.ReaderAt, info os.FileInfo, cuts []int64) (map[int64]PrefixProof, error) {
	if info == nil {
		return nil, errors.New("原生文件元数据缺失，无法缓存前缀摘要")
	}
	for _, cut := range cuts {
		if err := checkPrefixCut(cut); err != nil {
			return nil, err
		}
		if cut > info.Size() {
			return nil, ErrPrefixShort
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil {
		return MultiPrefixDigest(ctx, src, cuts)
	}
	want := make([]int64, 0, len(cuts))
	seen := make(map[int64]bool, len(cuts))
	for _, cut := range cuts {
		if seen[cut] {
			continue
		}
		seen[cut] = true
		want = append(want, cut)
	}
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
	key := filepath.Clean(path)

	cached := map[int64]PrefixProof{}
	missing := []int64{}
	var startOff int64
	var startProof PrefixProof
	var seq uint64
	c.mu.Lock()
	// seq orders entries for pruning; it is part of the cache state, so it must
	// only ever be read or written while c.mu is held.
	c.seq++
	seq = c.seq
	entry := c.files[key]
	if entry != nil && !samePrefixGeneration(entry.info, info) {
		delete(c.files, key)
		entry = nil
	}
	if entry != nil {
		entry.used = seq
		for cut, proof := range entry.cuts {
			cached[cut] = clonePrefixProof(proof)
		}
		for _, cut := range want {
			if _, ok := cached[cut]; ok {
				continue
			}
			missing = append(missing, cut)
		}
		// Resume from the largest verified cut below the first missing one.
		if len(missing) > 0 {
			for cut, proof := range cached {
				if cut <= missing[0] && cut > startOff {
					startOff, startProof = cut, proof
				}
			}
		}
	} else {
		missing = want
	}
	c.mu.Unlock()

	computed := map[int64]PrefixProof{}
	if len(missing) > 0 {
		var err error
		computed, err = extendPrefixDigests(ctx, src, startOff, startProof, missing)
		if err != nil {
			return nil, err
		}
		// A file that changed while hashing must not enter the cache: the proof
		// could describe a mix of old and new bytes.
		if err := verifyPrefixedSource(path, info); err != nil {
			return nil, err
		}
	}

	c.mu.Lock()
	entry = c.files[key]
	if entry != nil && !samePrefixGeneration(entry.info, info) {
		delete(c.files, key)
		entry = nil
	}
	if entry == nil {
		entry = &prefixFileEntry{info: info, cuts: map[int64]PrefixProof{}}
		c.files[key] = entry
	}
	entry.used = seq
	for cut, proof := range computed {
		if len(entry.cuts) >= prefixDigestCacheCuts {
			// Reset the cut set instead of evicting arbitrary small cuts; the next
			// lookup rehashes from the requested cuts of the current generation.
			entry.cuts = map[int64]PrefixProof{}
		}
		entry.cuts[cut] = clonePrefixProof(proof)
	}
	out := make(map[int64]PrefixProof, len(want))
	for cut, proof := range cached {
		out[cut] = proof
	}
	for cut, proof := range computed {
		out[cut] = clonePrefixProof(proof)
	}
	c.pruneLocked()
	c.mu.Unlock()
	return out, nil
}

// pruneLocked bounds the number of retained files. Caller holds c.mu.
func (c *PrefixDigestCache) pruneLocked() {
	for len(c.files) > prefixDigestCacheFiles {
		var oldestKey string
		var oldest uint64
		for key, entry := range c.files {
			if oldestKey == "" || entry.used < oldest {
				oldestKey, oldest = key, entry.used
			}
		}
		delete(c.files, oldestKey)
	}
}

// ProofAt returns the proof for one cut; it is Proofs for the common single-cut
// read path (NativeWindowStore anchor verification).
func (c *PrefixDigestCache) ProofAt(ctx context.Context, path string, src io.ReaderAt, info os.FileInfo, cut int64) (PrefixProof, error) {
	proofs, err := c.Proofs(ctx, path, src, info, []int64{cut})
	if err != nil {
		return PrefixProof{}, err
	}
	return proofs[cut], nil
}

// ProofsForFile mirrors PrefixDigestsForFile with caching. The file is opened
// once, its metadata labels the cache generation, and the whole path is checked
// unchanged before and after the read.
func (c *PrefixDigestCache) ProofsForFile(ctx context.Context, path string, cuts []int64, maxBytes int64) (map[int64]PrefixProof, error) {
	for _, cut := range cuts {
		if err := checkPrefixCut(cut); err != nil {
			return nil, err
		}
		if cut > maxBytes {
			return nil, ErrPrefixTooLarge
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if err := verifySourceUnchanged(path, file, before); err != nil {
		return nil, err
	}
	proofs, err := c.Proofs(ctx, path, file, before, cuts)
	if err != nil {
		return nil, err
	}
	if c == nil {
		// The uncached pass must run the same post-read guard PrefixDigestsForFile does.
		if err := verifySourceUnchanged(path, file, before); err != nil {
			return nil, err
		}
	}
	return proofs, nil
}

// DigestForFile mirrors PrefixDigest with caching.
func (c *PrefixDigestCache) DigestForFile(ctx context.Context, path string, n, maxBytes int64) (string, []byte, error) {
	if n > maxBytes {
		return "", nil, ErrPrefixTooLarge
	}
	proofs, err := c.ProofsForFile(ctx, path, []int64{n}, maxBytes)
	if err != nil {
		return "", nil, err
	}
	proof := proofs[n]
	return proof.SHA256, append([]byte(nil), proof.Hasher...), nil
}

// extendPrefixDigests hashes [startOff, cut) for every requested cut, resuming
// from startProof's SHA-256 state. startProof must be empty when startOff is 0.
// Each source byte is read at most once, in reads of at most one MiB.
func extendPrefixDigests(ctx context.Context, src io.ReaderAt, startOff int64, startProof PrefixProof, cuts []int64) (map[int64]PrefixProof, error) {
	h := sha256.New()
	if startOff > 0 {
		if len(startProof.Hasher) == 0 {
			return nil, errors.New("前缀缓存缺少哈希状态")
		}
		unmarshaler, ok := h.(encoding.BinaryUnmarshaler)
		if !ok {
			return nil, errors.New("sha256 状态不可反序列化")
		}
		if err := unmarshaler.UnmarshalBinary(startProof.Hasher); err != nil {
			return nil, err
		}
	}
	out := make(map[int64]PrefixProof, len(cuts))
	buf := make([]byte, multiPrefixChunk)
	off := startOff
	for _, cut := range cuts {
		for off < cut {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			want := min(cut-off, int64(len(buf)))
			n, err := src.ReadAt(buf[:want], off)
			if n < 0 || int64(n) > want {
				return nil, errors.New("原生文件读取返回了无效字节数")
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			if n == 0 && err == nil {
				return nil, io.ErrNoProgress
			}
			if int64(n) < want && errors.Is(err, io.EOF) {
				return nil, ErrPrefixShort
			}
			h.Write(buf[:n])
			off += int64(n)
		}
		proof, err := snapshotPrefix(h)
		if err != nil {
			return nil, err
		}
		out[cut] = proof
	}
	return out, nil
}

// verifyPrefixedSource compares the path with the metadata the cached bytes were
// read under. A changed size, modification time, or a replaced path fails with
// ErrPrefixSourceChanged; the caller then rehashes instead of trusting the proof.
func verifyPrefixedSource(path string, want os.FileInfo) error {
	now, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return ErrPrefixSourceChanged
	}
	if err != nil {
		return err
	}
	if !samePrefixGeneration(want, now) {
		return ErrPrefixSourceChanged
	}
	return nil
}

// Used only by tests to prove that a lookup with unchanged metadata does not
// read the source again; it reports the cached cut set of path.
func (c *PrefixDigestCache) cachedCuts(path string) []int64 {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.files[filepath.Clean(path)]
	if entry == nil {
		return nil
	}
	cuts := make([]int64, 0, len(entry.cuts))
	for cut := range entry.cuts {
		cuts = append(cuts, cut)
	}
	sort.Slice(cuts, func(i, j int) bool { return cuts[i] < cuts[j] })
	return cuts
}
