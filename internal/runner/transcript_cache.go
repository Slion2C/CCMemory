package runner

import (
	"context"
	"errors"
	"path/filepath"

	"agentrepo/internal/live"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

var errObservedSourceChanged = errors.New("native source changed during observation")

// transcriptCache is diagnostic state for the last window read for one copy. It
// keeps offsets and counts only, never native or canonical lines. It never
// authorizes a read: every NativeWindowStore.Read rehashes the anchored prefix.
type transcriptCache struct {
	cut  lineage.NativeCut
	head lineage.Head
	size int64
	more bool
}

// readObservedWindow returns the bounded window of the native file that follows
// hub. Records before hub are parsed and discarded, never retained. A stored
// anchor is reused only after its whole prefix is hashed again. A file that does
// not reproduce hub returns lineage.ErrConflict. A file changed during the read
// returns errObservedSourceChanged.
func (p *ProtocolRunner) readObservedWindow(ctx context.Context, item sessions.Session, id string, hub lineage.Head) (livesync.NativeWindow, error) {
	if err := ctx.Err(); err != nil {
		return livesync.NativeWindow{}, err
	}
	// An empty Dir would resolve the anchor directory against the process working
	// directory, so the read is refused instead.
	if p.Dir == "" {
		return livesync.NativeWindow{}, errors.New("native window anchors need a runner directory")
	}
	adapter := p.Adapters[item.Agent]
	if adapter == nil {
		return livesync.NativeWindow{}, errors.New("native transcript adapter unavailable")
	}
	store := livesync.NativeWindowStore{
		Dir:           filepath.Join(p.Dir, "runner", "live", "native-anchors"),
		FormatID:      item.Agent + "/" + lineage.RecordFormat + "/redaction-v1",
		PrefixDigests: p.PrefixDigests,
	}
	win, err := store.Read(ctx, item.File, item.File, adapter, hub)
	if errors.Is(err, livesync.ErrNativeRace) {
		err = errObservedSourceChanged
	}
	if err != nil {
		return livesync.NativeWindow{}, err
	}
	if p.transcriptCache == nil {
		p.transcriptCache = map[string]transcriptCache{}
	}
	last := win.Transcript.Heads[len(win.Transcript.Heads)-1]
	p.transcriptCache[id] = transcriptCache{cut: win.Transcript.Cut, head: last, size: win.ObservedSize, more: win.More}
	return win, nil
}

// readObserved returns the first bounded window of the native file, starting at
// the empty head. Production reads at a Hub head through readObservedWindow. This
// call keeps the shape the cache tests use.
func (p *ProtocolRunner) readObserved(ctx context.Context, item sessions.Session, id string) (lineage.Transcript, error) {
	win, err := p.readObservedWindow(ctx, item, id, lineage.EmptyHead())
	if err != nil {
		return lineage.Transcript{}, err
	}
	return win.Transcript, nil
}
