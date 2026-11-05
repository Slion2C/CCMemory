package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// errSourceChanged reports that the native file changed while one transcript read was in
// progress. Nothing from that read is cached, and the next tick reads again.
var errSourceChanged = errors.New("native source changed during a transcript read")

// canonicalScanCache is what the last consistent transcript read left behind for one native
// file. cut is the native cut of that read, and head is the canonical head at that cut,
// exactly as FlushCanonical compares it. prefix is the digest of native bytes
// [0, cut.Offset). size and mtime identify the file version the read saw.
type canonicalScanCache struct {
	cut    lineage.NativeCut
	head   lineage.Head
	prefix string
	size   int64
	mtime  int64
}

// readCanonicalScan returns the transcript FlushCanonical needs from the Hub's head onward.
// Heads[0] of an incremental transcript is the cached head, and Base records its position.
// The shortcut and the continuation both require the Hub's head to equal the cached head
// exactly, so a head with the same record count and another chain hash is never taken as
// the cached position. Such a head, and a Hub behind the cache, get the whole file.
// FlushCanonical reports any divergence at the flush boundary.
func (l *liveSync) readCanonicalScan(ctx context.Context, item sessions.Session, hub lineage.Head) (lineage.Transcript, error) {
	if l.scanCache == nil {
		l.scanCache = map[string]canonicalScanCache{}
	}
	adapter := l.adapters[item.Agent]
	f, err := os.Open(item.File)
	if err != nil {
		return lineage.Transcript{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return lineage.Transcript{}, err
	}
	cache, cached := l.scanCache[item.File]
	if cached && hub.Records >= cache.head.Records {
		// Equal records with another hash is divergence. Only an exact head match, or a Hub
		// ahead of the cache, may continue from the cache.
		if hub == cache.head || hub.Records > cache.head.Records {
			if hub == cache.head && unchangedSince(info, cache) {
				// Nothing changed and the Hub is at the cached head. The native file is not read.
				return lineage.Transcript{Base: cache.head, Heads: []lineage.Head{cache.head}, Cut: cache.cut, Complete: true}, nil
			}
			scan, ok, err := l.extendCachedScan(ctx, f, info, item, adapter, cache)
			if err != nil {
				return lineage.Transcript{}, err
			}
			if ok {
				return scan, nil
			}
		}
	}
	return l.fullCanonicalScan(ctx, f, info, item, adapter)
}

// unchangedSince reports whether the file still has the size and modification time the
// cache recorded.
func unchangedSince(info os.FileInfo, cache canonicalScanCache) bool {
	return cache.size == info.Size() && cache.mtime == info.ModTime().UnixNano()
}

// extendCachedScan parses only the records after the cached cut. Every byte it uses comes
// from the same open handle, and parsing stops at the size observed when the read started.
// The prefix proof hashes [0, cut) from that handle. A replacement that lands after the
// proof is caught by the final stat, so nothing from such a read is cached. It returns ok
// false when the prefix no longer matches, and the caller then reads the whole file.
func (l *liveSync) extendCachedScan(ctx context.Context, f *os.File, info os.FileInfo, item sessions.Session, adapter sessions.TranscriptAdapter, cache canonicalScanCache) (lineage.Transcript, bool, error) {
	size := info.Size()
	cut := cache.cut.Offset
	if cut > size {
		return lineage.Transcript{}, false, nil
	}
	if cut > maxPrefixVerifyBytes {
		return lineage.Transcript{}, false, livesync.ErrPrefixTooLarge
	}
	// The prefix proof. Its hash continues over the new bytes below, so the digest of the new
	// cut needs no second read of the prefix.
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, cut)); err != nil {
		return lineage.Transcript{}, false, err
	}
	if hex.EncodeToString(h.Sum(nil)) != cache.prefix {
		return lineage.Transcript{}, false, nil
	}
	if l.scanHook != nil {
		l.scanHook()
	}
	// Parse only what this read may use: the records after the cut, up to the size seen at the
	// start. The parser's read-ahead stays inside that bound.
	l.transcriptReads.Add(1)
	out := lineage.Transcript{Base: cache.head, Heads: []lineage.Head{cache.head}, Cut: cache.cut}
	out, err := lineage.ExtendTranscript(ctx, io.NewSectionReader(f, cut, size-cut), adapter, out)
	if err != nil {
		return lineage.Transcript{}, false, err
	}
	if out.Cut.Offset > cut {
		if _, err := io.Copy(h, io.NewSectionReader(f, cut, out.Cut.Offset-cut)); err != nil {
			return lineage.Transcript{}, false, err
		}
	}
	if err := unchangedFile(f, info); err != nil {
		return lineage.Transcript{}, false, err
	}
	l.scanCache[item.File] = canonicalScanCache{
		cut: out.Cut, head: out.Heads[len(out.Heads)-1], prefix: hex.EncodeToString(h.Sum(nil)),
		size: size, mtime: info.ModTime().UnixNano(),
	}
	return out, true, nil
}

// fullCanonicalScan reads the whole file from the start, bounded to the size seen at the
// start, and caches the cut it reached. The digest of that cut comes from the same handle.
func (l *liveSync) fullCanonicalScan(ctx context.Context, f *os.File, info os.FileInfo, item sessions.Session, adapter sessions.TranscriptAdapter) (lineage.Transcript, error) {
	size := info.Size()
	l.transcriptReads.Add(1)
	scan, err := lineage.ReadTranscript(ctx, io.NewSectionReader(f, 0, size), adapter)
	if err != nil {
		return lineage.Transcript{}, err
	}
	if scan.Cut.Offset > maxPrefixVerifyBytes {
		return lineage.Transcript{}, livesync.ErrPrefixTooLarge
	}
	var h hash.Hash = sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, scan.Cut.Offset)); err != nil {
		return lineage.Transcript{}, err
	}
	if err := unchangedFile(f, info); err != nil {
		return lineage.Transcript{}, err
	}
	l.scanCache[item.File] = canonicalScanCache{
		cut: scan.Cut, head: scan.Heads[len(scan.Heads)-1], prefix: hex.EncodeToString(h.Sum(nil)),
		size: size, mtime: info.ModTime().UnixNano(),
	}
	return scan, nil
}

// unchangedFile re-stats the open handle. A file whose size or modification time moved
// during a read gives a read that mixes two versions, so the read is reported and not
// cached.
func unchangedFile(f *os.File, before os.FileInfo) error {
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return errSourceChanged
	}
	return nil
}
