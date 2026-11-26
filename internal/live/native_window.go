package livesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

var (
	// ErrNativeRace means the native file was truncated, replaced or removed while it was read.
	ErrNativeRace = errors.New("原生文件在读取期间被截断或替换")
	// ErrNativeCanonicalConflict means the native file does not reproduce the Hub head.
	// It is the lineage conflict value itself, so errors.Is matches either name.
	ErrNativeCanonicalConflict = lineage.ErrConflict
	// ErrNativeSourceTooLarge means the native file is larger than MaxSourceBytes.
	ErrNativeSourceTooLarge = errors.New("原生文件超过读取上限")
	// ErrNativeRecordTooLarge means one native record does not fit in a window's raw section.
	ErrNativeRecordTooLarge = errors.New("原生记录超过单窗口原始字节上限")
	// ErrNativeIndexCorrupt means the anchor index failed validation. It is never overwritten.
	ErrNativeIndexCorrupt = errors.New("原生窗口索引损坏")
	// ErrNativeIndexVersion means the anchor index has a version this build does not read.
	ErrNativeIndexVersion = errors.New("原生窗口索引版本不受支持")
	// ErrNativeConfig means a NativeWindowStore field or argument is unusable.
	ErrNativeConfig = errors.New("原生窗口配置无效")
)

const (
	nativeDefaultMaxSource   int64 = 8 << 30
	nativeIndexVersion             = 1
	nativeIndexMaxAnchors          = 128
	nativeWindowMaxRecords         = 256
	nativeWindowMaxCanonical int64 = 512 << 10
)

// nativeWindowRawLimit caps the raw native bytes one window may feed the parser (16 MiB).
// It is a variable only so tests can lower it. Production code never changes it.
var nativeWindowRawLimit int64 = 16 << 20

// NativeWindowStore.Read may be called concurrently for one (Dir, FormatID, key): the ProtocolRunner
// observation pool and the LiveSync preparation pool share the same anchor directory. Each index
// file is therefore guarded by a process-wide keyed lock.
//
// The table is reference counted, so a long-lived runner does not retain one mutex per native
// session forever. The count includes waiters: an entry is removed only when no goroutine holds or
// waits for its mutex, so a release never races a lookup onto a second mutex for the same index.
var (
	nativeWindowLocksMu sync.Mutex
	nativeWindowLocks   = map[string]*nativeWindowLockEntry{}
)

// nativeWindowLockEntry is the mutex for one anchor index plus the number of goroutines using it.
type nativeWindowLockEntry struct {
	mu   sync.Mutex
	refs int
}

// nativeWindowLockID names one anchor index. Directories that clean to the same path share a lock;
// different files or formats never wait on each other, so parsing a large transcript does not
// serialize unrelated sessions.
func nativeWindowLockID(dir, format, key string) string {
	return filepath.Clean(dir) + "\x00" + format + "\x00" + key
}

// lockNativeWindow returns the release func for the anchor index of (dir, format, key) and blocks
// until that index is free. The returned func must be called exactly once.
func lockNativeWindow(dir, format, key string) func() {
	id := nativeWindowLockID(dir, format, key)
	nativeWindowLocksMu.Lock()
	entry := nativeWindowLocks[id]
	if entry == nil {
		entry = &nativeWindowLockEntry{}
		nativeWindowLocks[id] = entry
	}
	entry.refs++
	nativeWindowLocksMu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		nativeWindowLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(nativeWindowLocks, id)
		}
		nativeWindowLocksMu.Unlock()
	}
}

// NativeWindowStore reads bounded windows of a native transcript after a Hub head.
//
// Dir is a private directory holding one anchor index per (FormatID, key). FormatID names the
// native format and its parse rules, so change it when the parse changes. MaxSourceBytes caps the
// file size Read accepts. Zero means 8 GiB. Values above 8 GiB are rejected because
// MultiPrefixDigest cannot verify a prefix that large.
type NativeWindowStore struct {
	Dir            string
	FormatID       string
	MaxSourceBytes int64
	// ReadPermit, when set, runs before each read of the native file with the byte count
	// about to be read. It returns a release func that is called after that read, or an
	// error that aborts Read. Nil means reads are not arbitrated.
	ReadPermit func(ctx context.Context, n int64) (release func(), err error)
	// PrefixDigests, when set, shares verified prefix proofs between the protocol
	// observation path and the live worker. The strict anchor check still runs for
	// every read; the cache only avoids rehashing bytes whose file metadata is
	// unchanged since they were verified. Nil keeps the uncached behaviour.
	PrefixDigests *PrefixDigestCache
}

// NativeWindow is one bounded window that follows the Hub head.
//
// Transcript.Base and Transcript.Heads[0] equal the hub. Transcript.Lines[i] is record
// hub.Records+i. More is true when a complete record, or the raw section limit, leaves bytes
// past Transcript.Cut. An unterminated trailing line leaves More false and Complete false.
// ObservedSize is the file size when Read opened it.
type NativeWindow struct {
	Transcript   lineage.Transcript
	More         bool
	ObservedSize int64
}

// Read returns the next bounded window after hub from the native file at path.
//
// It reuses a stored anchor only after the anchor's whole prefix is hashed again and matches the
// stored SHA-256 and hash state. Without a usable anchor, it parses from the start. Records before
// hub are parsed and discarded, never retained. Any error returns the zero NativeWindow and leaves
// the stored index unchanged. A hub that the file does not reproduce returns ErrNativeCanonicalConflict.
//
// Concurrent Read calls for one (Dir, FormatID, key) are safe. The stored index is read under the
// keyed lock, the parse and prefix hash run with the lock released, and the save takes the lock
// again to reload the freshest index and merge the anchors this read verified. Different files
// therefore never serialize behind each other's computation.
func (s NativeWindowStore) Read(ctx context.Context, key, path string, adapter sessions.TranscriptAdapter, hub lineage.Head) (NativeWindow, error) {
	if err := s.validate(key, adapter, hub); err != nil {
		return NativeWindow{}, err
	}
	idx, err := s.loadForRead(key)
	if err != nil {
		return NativeWindow{}, err
	}
	src, err := openNativeSource(ctx, path, s.maxSource(), s.ReadPermit, s.PrefixDigests)
	if err != nil {
		return NativeWindow{}, err
	}
	defer src.f.Close()
	win, idx, stale, err := s.read(ctx, src, idx, adapter, hub)
	if err == nil {
		// Global completeness is the observed final byte. The window helper's Complete also
		// reflects the raw section cap, so it is not used.
		win.Transcript.Complete, err = src.endsWithNewline()
	}
	if ctx.Err() == nil && src.changed() {
		return NativeWindow{}, ErrNativeRace
	}
	if err != nil {
		return NativeWindow{}, err
	}
	if err := ctx.Err(); err != nil {
		return NativeWindow{}, err
	}
	if err := s.mergeAndSave(key, idx, stale); err != nil {
		return NativeWindow{}, err
	}
	return win, nil
}

// loadForRead returns the stored index a Read starts from. The keyed lock is held only for the disk
// read; the parse that follows runs unlocked.
func (s NativeWindowStore) loadForRead(key string) (nativeIndex, error) {
	unlock := lockNativeWindow(s.Dir, s.FormatID, key)
	defer unlock()
	return s.load(key)
}

// mergeAndSave persists the anchors one Read verified. It takes the keyed lock again, reloads the
// freshest on-disk index and merges into it, so a concurrent reader's anchors are never overwritten
// with a stale copy. stale lists the stored anchors this read proved belong to an older generation
// of the native file (the prefix hash no longer matches); they are never re-added from the reloaded
// index. A corrupt index still fails closed: it is never replaced. When the merge adds nothing, the
// write is skipped: rewriting an identical index would only force another fsync and another Windows
// rename window.
func (s NativeWindowStore) mergeAndSave(key string, computed nativeIndex, stale []storedAnchor) error {
	unlock := lockNativeWindow(s.Dir, s.FormatID, key)
	defer unlock()
	latest, err := s.load(key)
	if err != nil {
		return err
	}
	merged := mergeAnchors(latest, computed, stale)
	if sameIndex(merged, latest) {
		return nil
	}
	return s.save(key, merged)
}

// read parses the window after hub starting from idx. It returns the window, the index with the
// anchors this read verified, and the stored anchors it proved stale. It writes nothing. Read
// applies the race guard before any save.
func (s NativeWindowStore) read(ctx context.Context, src *nativeSource, idx nativeIndex, adapter sessions.TranscriptAdapter, hub lineage.Head) (NativeWindow, nativeIndex, []storedAnchor, error) {
	pos, stale, err := src.start(ctx, &idx, hub)
	if err != nil {
		return NativeWindow{}, nativeIndex{}, nil, err
	}
	skipped := false
	for pos.anchor.Head.Records < hub.Records {
		want := int(min(hub.Records-pos.anchor.Head.Records, nativeWindowMaxRecords))
		_, more, next, err := src.step(ctx, adapter, pos, want)
		if err != nil {
			return NativeWindow{}, nativeIndex{}, nil, err
		}
		if !more && next.anchor.Head.Records < hub.Records {
			return NativeWindow{}, nativeIndex{}, nil, ErrNativeCanonicalConflict // the file ends before the hub
		}
		pos, skipped = next, true
	}
	if pos.anchor.Head != hub {
		return NativeWindow{}, nativeIndex{}, nil, ErrNativeCanonicalConflict
	}
	var hubAnchor storedAnchor
	if skipped {
		if hubAnchor, err = pos.stored(); err != nil {
			return NativeWindow{}, nativeIndex{}, nil, err
		}
	}
	win, more, next, err := src.step(ctx, adapter, pos, nativeWindowMaxRecords)
	if err != nil {
		return NativeWindow{}, nativeIndex{}, nil, err
	}
	if skipped {
		addAnchor(&idx, hubAnchor)
	}
	if next.anchor.Head.Records > hub.Records {
		end, err := next.stored()
		if err != nil {
			return NativeWindow{}, nativeIndex{}, nil, err
		}
		addAnchor(&idx, end)
	}
	return NativeWindow{Transcript: win, More: more, ObservedSize: src.observed}, idx, stale, nil
}

func (s NativeWindowStore) validate(key string, adapter sessions.TranscriptAdapter, hub lineage.Head) error {
	switch {
	case s.Dir == "" || s.FormatID == "" || key == "" || adapter == nil:
		return ErrNativeConfig
	case s.MaxSourceBytes < 0 || s.maxSource() > nativeDefaultMaxSource:
		return ErrNativeConfig
	case !hub.Valid():
		return ErrNativeCanonicalConflict
	}
	return nil
}

func (s NativeWindowStore) maxSource() int64 {
	if s.MaxSourceBytes == 0 {
		return nativeDefaultMaxSource
	}
	return s.MaxSourceBytes
}

// nativeSource is the open native file and the size observed when it was opened. ra is the
// file with every read passed through the ReadPermit hook.
type nativeSource struct {
	f        *os.File
	ra       io.ReaderAt
	path     string
	initial  os.FileInfo // metadata captured when the file was opened; the race guard compares against it
	observed int64
	cache    *PrefixDigestCache
}

// permitReaderAt passes each ReadAt through the optional permit hook. A nil permit reads directly.
type permitReaderAt struct {
	ctx    context.Context
	f      *os.File
	permit func(ctx context.Context, n int64) (func(), error)
}

func (p permitReaderAt) ReadAt(b []byte, off int64) (int, error) {
	if p.permit == nil {
		return p.f.ReadAt(b, off)
	}
	release, err := p.permit(p.ctx, int64(len(b)))
	if err != nil {
		return 0, err
	}
	if release != nil {
		defer release()
	}
	return p.f.ReadAt(b, off)
}

func openNativeSource(ctx context.Context, path string, limit int64, permit func(context.Context, int64) (func(), error), cache *PrefixDigestCache) (*nativeSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("原生文件不是常规文件")
	}
	if fi.Size() > limit {
		f.Close()
		return nil, ErrNativeSourceTooLarge
	}
	return &nativeSource{f: f, ra: permitReaderAt{ctx: ctx, f: f, permit: permit}, path: path, initial: fi, observed: fi.Size(), cache: cache}, nil
}

// changed reports whether the handle or the path no longer matches the metadata captured when the
// file was opened. Any change in size, mtime or identity, growth included, is a race for the
// caller to retry. Metadata is only a race guard. A match is not evidence that the bytes are unchanged.
func (s *nativeSource) changed() bool {
	fi, err := s.f.Stat()
	if err != nil {
		return true
	}
	pi, err := os.Stat(s.path)
	if err != nil {
		return true
	}
	return !sameMetadata(fi, s.initial) || !sameMetadata(pi, s.initial)
}

func sameMetadata(fi, initial os.FileInfo) bool {
	return os.SameFile(fi, initial) && fi.Size() == initial.Size() && fi.ModTime().Equal(initial.ModTime())
}

func (s *nativeSource) endsWithNewline() (bool, error) {
	if s.observed == 0 {
		return true, nil
	}
	var last [1]byte
	if _, err := s.ra.ReadAt(last[:], s.observed-1); err != nil {
		return false, err
	}
	return last[0] == '\n', nil
}

// start picks the position to resume from: the stored anchor with the largest record count at or
// below hub, verified, or the empty position. If the anchor's bytes changed, it and every later
// anchor are dropped, since their prefixes include the changed bytes; the dropped anchors are
// returned as stale so a later merge never re-adds them from the reloaded index.
func (s *nativeSource) start(ctx context.Context, idx *nativeIndex, hub lineage.Head) (nativePosition, []storedAnchor, error) {
	best := -1
	for i, a := range idx.Anchors {
		if a.Head.Records <= hub.Records {
			best = i
		}
	}
	if best < 0 {
		return emptyPosition(), nil, nil
	}
	pos, ok, err := s.verify(ctx, idx.Anchors[best])
	if err != nil {
		return nativePosition{}, nil, err
	}
	if ok {
		return pos, nil, nil
	}
	stale := append([]storedAnchor(nil), idx.Anchors[best:]...)
	idx.Anchors = idx.Anchors[:best]
	return emptyPosition(), stale, nil
}

// verify hashes the whole native prefix [0, Cut.Offset) again. It accepts the anchor only when the
// SHA-256 and the hash state both match. The hash state seeds later hashing, so it comes from the
// actual bytes read now. With PrefixDigests set, an unchanged file reuses the proof it verified
// earlier; any metadata change misses the cache and rehashes the prefix.
func (s *nativeSource) verify(ctx context.Context, a storedAnchor) (nativePosition, bool, error) {
	if a.Cut.Offset > s.observed {
		return nativePosition{}, false, nil
	}
	var proof PrefixProof
	var err error
	if s.cache != nil {
		proof, err = s.cache.ProofAt(ctx, s.path, s.ra, s.initial, a.Cut.Offset)
		if errors.Is(err, ErrPrefixSourceChanged) {
			// The bytes changed while the cache was validating them. The anchor is
			// not proven; the read restarts from the empty position and the
			// post-read race guard fails the window closed.
			return nativePosition{}, false, nil
		}
	} else {
		var proofs map[int64]PrefixProof
		proofs, err = MultiPrefixDigest(ctx, s.ra, []int64{a.Cut.Offset})
		if err == nil {
			proof = proofs[a.Cut.Offset]
		}
	}
	if errors.Is(err, ErrPrefixShort) {
		return nativePosition{}, false, nil
	}
	if err != nil {
		return nativePosition{}, false, err
	}
	if proof.SHA256 != a.SHA256 || !bytes.Equal(proof.Hasher, a.Hasher) {
		return nativePosition{}, false, nil
	}
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(proof.Hasher); err != nil {
		return nativePosition{}, false, err
	}
	return nativePosition{anchor: lineage.TranscriptAnchor{Cut: a.Cut, Head: a.Head}, h: h}, true, nil
}

// step reads at most maxRecords records after pos from a raw section of at most
// nativeWindowRawLimit bytes. more is true when a complete record or the section cap leaves bytes
// past the window's cut. The returned position's hash covers exactly the parsed bytes. Bytes the
// parser read ahead, such as a lookahead record, are fed to the hash only if they are parsed.
func (s *nativeSource) step(ctx context.Context, adapter sessions.TranscriptAdapter, pos nativePosition, maxRecords int) (lineage.Transcript, bool, nativePosition, error) {
	off := pos.anchor.Cut.Offset
	remaining := s.observed - off
	if remaining < 0 {
		return lineage.Transcript{}, false, nativePosition{}, ErrNativeRace
	}
	capped := remaining > nativeWindowRawLimit
	feed := &feedCapture{r: io.NewSectionReader(s.ra, off, min(remaining, nativeWindowRawLimit))}
	win, more, err := lineage.ReadTranscriptWindow(ctx, feed, adapter, pos.anchor, maxRecords, nativeWindowMaxCanonical)
	if err != nil {
		return lineage.Transcript{}, false, nativePosition{}, err
	}
	if len(win.Lines) == 0 && (more || capped) {
		return lineage.Transcript{}, false, nativePosition{}, ErrNativeRecordTooLarge
	}
	n := win.Cut.Offset - off
	if n < 0 || n > int64(feed.buf.Len()) {
		return lineage.Transcript{}, false, nativePosition{}, fmt.Errorf("原生窗口游标越界")
	}
	pos.h.Write(feed.buf.Bytes()[:n])
	next := nativePosition{
		anchor: lineage.TranscriptAnchor{Cut: win.Cut, Head: win.Heads[len(win.Heads)-1]},
		h:      pos.h,
	}
	return win, more || capped, next, nil
}

// feedCapture keeps every byte the window parser consumed. The hash is extended over the parsed
// prefix of these bytes, so the file is never read a second time for the hash.
type feedCapture struct {
	r   io.Reader
	buf bytes.Buffer
}

func (c *feedCapture) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.buf.Write(p[:n])
	return n, err
}

// nativePosition is a verified cut and the SHA-256 state over exactly [0, anchor.Cut.Offset).
type nativePosition struct {
	anchor lineage.TranscriptAnchor
	h      hash.Hash
}

func emptyPosition() nativePosition {
	return nativePosition{anchor: lineage.EmptyAnchor(), h: sha256.New()}
}

func (p nativePosition) stored() (storedAnchor, error) {
	state, err := p.h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return storedAnchor{}, err
	}
	return storedAnchor{
		Cut:    p.anchor.Cut,
		Head:   p.anchor.Head,
		SHA256: hex.EncodeToString(p.h.Sum(nil)),
		Hasher: state,
	}, nil
}

// nativeIndex is the persisted anchor set for one (FormatID, key). Anchors are ordered by record count.
type nativeIndex struct {
	Version   int            `json:"version"`
	Format    string         `json:"format"`
	KeyDigest string         `json:"keyDigest"`
	Anchors   []storedAnchor `json:"anchors"`
}

// storedAnchor is a completed parse of the native prefix [0, Cut.Offset). It keeps only offsets,
// counts, hashes and the hash state. It never keeps native content.
type storedAnchor struct {
	Cut    lineage.NativeCut `json:"cut"`
	Head   lineage.Head      `json:"head"`
	SHA256 string            `json:"sha256"`
	Hasher []byte            `json:"hasher"`
}

func (a storedAnchor) valid() bool {
	c := a.Cut
	if c.Records < 1 || c.Records != a.Head.Records || c.Offset < 0 || !a.Head.Valid() ||
		!lineage.ValidHash(c.Hash) || c.AdapterVersion != lineage.RecordFormat || !lineage.ValidHash(a.SHA256) {
		return false
	}
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(a.Hasher); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == a.SHA256
}

// chained reports whether x and y can describe one native file: the anchor with fewer records also
// has smaller native and canonical offsets. Two anchors of the same file always satisfy this.
func chained(x, y storedAnchor) bool {
	if x.Head.Records > y.Head.Records {
		x, y = y, x
	}
	return x.Head.Records < y.Head.Records && x.Cut.Offset < y.Cut.Offset && x.Head.Offset < y.Head.Offset
}

// addAnchor inserts a verified anchor. It drops any stored anchor that cannot describe the same file
// (those are stale), then keeps at most nativeIndexMaxAnchors, thinning the set evenly.
func addAnchor(idx *nativeIndex, a storedAnchor) {
	kept := make([]storedAnchor, 0, len(idx.Anchors)+1)
	for _, old := range idx.Anchors {
		if chained(old, a) {
			kept = append(kept, old)
		}
	}
	kept = append(kept, a)
	sort.Slice(kept, func(i, j int) bool { return kept[i].Head.Records < kept[j].Head.Records })
	for len(kept) > nativeIndexMaxAnchors {
		kept = dropSparsest(kept)
	}
	idx.Anchors = kept
}

// dropSparsest removes the interior anchor whose neighbours are closest together. The first and
// last anchors always stay, so the set keeps its start and its newest end.
func dropSparsest(a []storedAnchor) []storedAnchor {
	best, bestGap := 1, int64(-1)
	for i := 1; i < len(a)-1; i++ {
		gap := a[i+1].Head.Records - a[i-1].Head.Records
		if bestGap < 0 || gap < bestGap {
			best, bestGap = i, gap
		}
	}
	return append(a[:best], a[best+1:]...)
}

// mergeAnchors unions the anchors one read verified into the freshest index on disk. base is the
// index reloaded under the keyed lock; computed is the index this read started from plus the
// anchors it verified; stale are stored anchors this read proved belong to an older generation of
// the native file.
//
// An anchor is only combined with anchors it chains with, so two indexes that describe different
// generations of the same native file are not mixed. computed wins a record-count conflict (it was
// just verified against the bytes this read observed), stale copies are never re-added, and every
// other base anchor that chains with the result is kept. A concurrent save therefore never rolls
// the newest stored anchor back.
func mergeAnchors(base, computed nativeIndex, stale []storedAnchor) nativeIndex {
	merged := computed
	records := make(map[int64]struct{}, len(computed.Anchors))
	for _, a := range computed.Anchors {
		records[a.Head.Records] = struct{}{}
	}
	staleByRecords := make(map[int64]storedAnchor, len(stale))
	for _, a := range stale {
		staleByRecords[a.Head.Records] = a
	}
	for _, a := range base.Anchors {
		if _, ok := records[a.Head.Records]; ok {
			continue // computed wins the record-count conflict
		}
		if old, ok := staleByRecords[a.Head.Records]; ok && sameAnchor(a, old) {
			continue // this read proved the bytes behind the stored anchor changed
		}
		compatible := true
		for _, m := range merged.Anchors {
			if !chained(m, a) {
				compatible = false
				break
			}
		}
		if !compatible {
			continue // base anchor belongs to another file generation
		}
		addAnchor(&merged, a)
		records[a.Head.Records] = struct{}{}
	}
	return merged
}

// sameAnchor reports whether two anchors persist the same verified parse.
func sameAnchor(a, b storedAnchor) bool {
	return a.Cut == b.Cut && a.Head == b.Head && a.SHA256 == b.SHA256 && bytes.Equal(a.Hasher, b.Hasher)
}

// sameIndex reports whether two indexes persist the same bytes, so an unchanged index is not
// rewritten.
func sameIndex(a, b nativeIndex) bool {
	if a.Version != b.Version || a.Format != b.Format || a.KeyDigest != b.KeyDigest || len(a.Anchors) != len(b.Anchors) {
		return false
	}
	for i := range a.Anchors {
		if !sameAnchor(a.Anchors[i], b.Anchors[i]) {
			return false
		}
	}
	return true
}

func (idx nativeIndex) ordered() bool {
	if len(idx.Anchors) > nativeIndexMaxAnchors {
		return false
	}
	for i, a := range idx.Anchors {
		if !a.valid() {
			return false
		}
		if i > 0 && (idx.Anchors[i-1].Head.Records >= a.Head.Records || !chained(idx.Anchors[i-1], a)) {
			return false
		}
	}
	return true
}

func (s NativeWindowStore) indexPath(key string) string {
	return filepath.Join(s.Dir, digest("native-window-index", s.FormatID, key)+".json")
}

// load returns the index for key. A missing file is an empty index. Any malformed, mismatched or
// unknown-version file is an error, so the caller never overwrites it.
func (s NativeWindowStore) load(key string) (nativeIndex, error) {
	want := nativeIndex{Version: nativeIndexVersion, Format: s.FormatID, KeyDigest: digest("native-window-key", key)}
	raw, err := os.ReadFile(s.indexPath(key))
	if errors.Is(err, os.ErrNotExist) {
		return want, nil
	}
	if err != nil {
		return nativeIndex{}, err
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return nativeIndex{}, fmt.Errorf("%w: %v", ErrNativeIndexCorrupt, err)
	}
	if header.Version != nativeIndexVersion {
		return nativeIndex{}, fmt.Errorf("%w: %d", ErrNativeIndexVersion, header.Version)
	}
	var idx nativeIndex
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&idx); err != nil {
		return nativeIndex{}, fmt.Errorf("%w: %v", ErrNativeIndexCorrupt, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nativeIndex{}, fmt.Errorf("%w: trailing data", ErrNativeIndexCorrupt)
	}
	if idx.Format != s.FormatID || idx.KeyDigest != want.KeyDigest || !idx.ordered() {
		return nativeIndex{}, fmt.Errorf("%w: owner or anchors", ErrNativeIndexCorrupt)
	}
	return idx, nil
}

func (s NativeWindowStore) save(key string, idx nativeIndex) error {
	raw, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	return atomicfile.Write(s.indexPath(key), raw)
}
