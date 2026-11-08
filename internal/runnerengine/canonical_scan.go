package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"agentrepo/internal/content"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

var errSourceChanged = errors.New("native source changed during a transcript read")

// All production native paths stream their content. The object admission
// limit is distinct from the fixed retained transcript/read-window limits.
const liveNativeSourceMaxBytes int64 = content.MaxObjectSize

// This is diagnostic last-result state only. It NEVER authorizes a cache hit.
// The durable NativeWindowStore must rehash acknowledged bytes on every read.
type canonicalScanCache struct {
	cut         lineage.NativeCut
	head        lineage.Head
	prefix      string
	complete    bool
	info        os.FileInfo
	size, mtime int64
	more        bool
}

type countedCanonicalAdapter struct {
	sessions.TranscriptAdapter
	first func()
}

func (a countedCanonicalAdapter) Decode(raw []byte) ([]sessions.Message, []sessions.Warning) {
	a.first()
	return a.TranscriptAdapter.Decode(raw)
}

// readCanonicalScan returns only a bounded window following the exact Hub head.
// Completed parse anchors avoid repeated acknowledged-prefix decoding, but the
// whole raw prefix is still strictly hashed. A scheduled tick queues this CPU/IO
// work and yields without waiting; direct compatibility calls are synchronous.
func (l *LiveSync) readCanonicalScan(ctx context.Context, item sessions.Session, hub lineage.Head) (lineage.Transcript, error) {
	if err := ctx.Err(); err != nil {
		return lineage.Transcript{}, err
	}
	info, err := os.Stat(item.File)
	if err != nil {
		return lineage.Transcript{}, err
	}
	if info.Size() > liveNativeSourceMaxBytes {
		return lineage.Transcript{}, livesync.ErrPrefixTooLarge
	}
	adapter := l.adapters[item.Agent]
	if adapter == nil {
		return lineage.Transcript{}, errors.New("native transcript adapter unavailable")
	}
	format := item.Agent + "/" + lineage.RecordFormat + "/redaction-v1"
	versionBytes, _ := json.Marshal(struct {
		Path, Format   string
		Size, Modified int64
		Hub            lineage.Head
	}{item.File, format, info.Size(), info.ModTime().UnixNano(), hub})
	sum := sha256.Sum256(versionBytes)
	version := hex.EncodeToString(sum[:])
	// Size/mtime only invalidate a job. They are not evidence that its bytes
	// still match; the job always performs the strict content verification.
	value, err := l.prepare(ctx, "canonical/"+item.File, version, func(job context.Context) (any, error) {
		parsed := false
		counted := countedCanonicalAdapter{TranscriptAdapter: adapter, first: func() {
			if !parsed {
				parsed = true
				l.transcriptReads.Add(1)
			}
		}}
		hooked := false
		store := livesync.NativeWindowStore{Dir: filepath.Join(l.dir, "native-anchors"), FormatID: format, MaxSourceBytes: liveNativeSourceMaxBytes}
		if l.scanHook != nil {
			store.ReadPermit = func(context.Context, int64) (func(), error) {
				if !hooked {
					hooked = true
					l.scanHook()
				}
				return nil, nil
			}
		}
		return store.Read(job, item.File, item.File, counted, hub)
	})
	if err != nil {
		if errors.Is(err, livesync.ErrNativeRace) || errors.Is(err, livesync.ErrPrefixSourceChanged) {
			err = errSourceChanged
		}
		if errors.Is(err, livesync.ErrNativeSourceTooLarge) {
			err = livesync.ErrPrefixTooLarge
		}
		return lineage.Transcript{}, err
	}
	window, ok := value.(livesync.NativeWindow)
	if !ok {
		return lineage.Transcript{}, errors.New("native preparation returned an invalid result")
	}
	if err := ctx.Err(); err != nil {
		return lineage.Transcript{}, err
	}
	if l.scanCache == nil {
		l.scanCache = map[string]canonicalScanCache{}
	}
	if len(window.Transcript.Heads) == 0 {
		return lineage.Transcript{}, errors.New("native window has no anchor")
	}
	l.scanCache[item.File] = canonicalScanCache{cut: window.Transcript.Cut, head: window.Transcript.Heads[len(window.Transcript.Heads)-1], complete: window.Transcript.Complete, info: info, size: window.ObservedSize, mtime: info.ModTime().UnixNano(), more: window.More}
	return window.Transcript, nil
}
