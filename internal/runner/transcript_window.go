package runner

import (
	"context"
	"errors"
	"io"
	"os"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// Planning windows use the same record, canonical byte and raw byte limits as the
// strict store windows. A planned boundary then matches a strict one.
const (
	planningMaxRecords   int   = 256
	planningMaxCanonical int64 = 512 << 10
	planningRawLimit     int64 = 16 << 20
	planningMaxSource    int64 = 8 << 30
)

// observeWindow returns the next bounded window of one copy. It reads at the
// current Hub head. When the native file no longer reproduces that head, it
// resolves the longest common head and reads the window from there. The
// window's Base is the head it starts from, and the caller uses that base for
// the fork decision.
func (p *ProtocolRunner) observeWindow(ctx context.Context, item sessions.Session, id string, s lineage.State) (lineage.Transcript, error) {
	win, err := p.readObservedWindow(ctx, item, id, s.HistoryHead)
	if err == nil {
		return win.Transcript, nil
	}
	if !errors.Is(err, lineage.ErrConflict) {
		return lineage.Transcript{}, err
	}
	common, err := p.commonHubHead(ctx, item, s)
	if err != nil {
		return lineage.Transcript{}, err
	}
	// The strict read proves the common head before any fork or upload.
	win, err = p.readObservedWindow(ctx, item, id, common)
	if err != nil {
		return lineage.Transcript{}, err
	}
	return win.Transcript, nil
}

// commonHubHead plans the longest head at or below s.HistoryHead that both the Hub
// history and the native file reproduce. It reads the native file once, from its
// start, and compares it with Hub history pages from the empty head. Only the
// current page and the current window stay in memory, and no prefix is hashed.
// The result is a plan. readObservedWindow proves it strictly before any use.
func (p *ProtocolRunner) commonHubHead(ctx context.Context, item sessions.Session, s lineage.State) (lineage.Head, error) {
	native, err := openNativeRecords(p, item)
	if err != nil {
		return lineage.Head{}, err
	}
	defer native.close()
	base := lineage.EmptyHead()
	for base.Records < s.HistoryHead.Records {
		page, err := p.Transport.ProtocolHistory(ctx, p.token, s.ID, base.Records)
		if err != nil {
			return lineage.Head{}, err
		}
		if page.From != base || len(page.Lines) == 0 {
			return lineage.Head{}, lineage.ErrConflict
		}
		for _, line := range page.Lines {
			next, err := lineage.Advance(base, []string{line})
			if err != nil {
				return lineage.Head{}, err
			}
			rec, ok, err := native.record(ctx, next.Records)
			if err != nil {
				return lineage.Head{}, err
			}
			// A missing record means the native file is shorter than the Hub. A
			// different record means the native file diverged. Both keep base.
			if !ok || rec.head != next || rec.line != line {
				return base, nil
			}
			base = next
		}
	}
	return base, nil
}

// nativeRecord is one canonical record of the native file and the chain head
// that it ends at.
type nativeRecord struct {
	line string
	head lineage.Head
}

// nativeRecords serves the canonical records of the native file in order. It holds
// one open handle and one window at a time. Each window resumes at the cut of the
// previous one, so every native record is parsed once. The handle, the path, the
// size and the mtime are checked before and after every window. Any change is
// livesync.ErrNativeRace.
type nativeRecords struct {
	p       *ProtocolRunner
	adapter sessions.TranscriptAdapter
	f       *os.File
	path    string
	initial os.FileInfo
	size    int64
	anchor  lineage.TranscriptAnchor
	win     lineage.Transcript
	more    bool
	loaded  bool
}

func openNativeRecords(p *ProtocolRunner, item sessions.Session) (*nativeRecords, error) {
	adapter := p.Adapters[item.Agent]
	if adapter == nil {
		return nil, errors.New("native transcript adapter unavailable")
	}
	f, err := os.Open(item.File)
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
		return nil, errors.New("native observation requires a regular file")
	}
	if fi.Size() > planningMaxSource {
		f.Close()
		return nil, livesync.ErrNativeSourceTooLarge
	}
	return &nativeRecords{p: p, adapter: adapter, f: f, path: item.File, initial: fi, size: fi.Size(), anchor: lineage.EmptyAnchor()}, nil
}

func (r *nativeRecords) close() {
	_ = r.f.Close()
}

// unchanged reports livesync.ErrNativeRace when the handle or the path no longer
// match the file opened at the start. Metadata is only a race guard. A match does
// not prove the bytes are unchanged, which is why the strict read follows.
func (r *nativeRecords) unchanged() error {
	fi, err := r.f.Stat()
	if err != nil {
		return err
	}
	pi, err := os.Stat(r.path)
	if err != nil {
		return err
	}
	mtime := r.initial.ModTime()
	if !os.SameFile(fi, r.initial) || !os.SameFile(pi, r.initial) ||
		fi.Size() != r.size || pi.Size() != r.size ||
		!fi.ModTime().Equal(mtime) || !pi.ModTime().Equal(mtime) {
		return livesync.ErrNativeRace
	}
	return nil
}

// advance parses the next window, which starts at the cut of the previous one.
func (r *nativeRecords) advance(ctx context.Context) error {
	if err := r.unchanged(); err != nil {
		return err
	}
	off := r.anchor.Cut.Offset
	remaining := r.size - off
	capped := remaining > planningRawLimit
	section := io.NewSectionReader(r.f, off, min(remaining, planningRawLimit))
	win, more, err := lineage.ReadTranscriptWindow(ctx, section, r.adapter, r.anchor, planningMaxRecords, planningMaxCanonical)
	if err != nil {
		return err
	}
	if len(win.Lines) == 0 && (more || capped) {
		return livesync.ErrNativeRecordTooLarge
	}
	if err := r.unchanged(); err != nil {
		return err
	}
	r.win, r.more, r.loaded = win, more || capped, true
	r.anchor = lineage.TranscriptAnchor{Cut: win.Cut, Head: win.Heads[len(win.Heads)-1]}
	return nil
}

// record returns the native record that ends at chain position n. ok is false
// when the native file ends before position n.
func (r *nativeRecords) record(ctx context.Context, n int64) (nativeRecord, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nativeRecord{}, false, err
		}
		if r.loaded {
			i := n - r.win.Base.Records
			if i < 0 {
				return nativeRecord{}, false, lineage.ErrConflict
			}
			if i < int64(len(r.win.Heads)) {
				rec := nativeRecord{head: r.win.Heads[i]}
				if i > 0 {
					rec.line = r.win.Lines[i-1]
				}
				return rec, true, nil
			}
			if !r.more {
				return nativeRecord{}, false, nil
			}
		}
		if err := r.advance(ctx); err != nil {
			return nativeRecord{}, false, err
		}
	}
}
