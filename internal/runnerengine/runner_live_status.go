package runnerengine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"agentrepo/internal/live"
	"agentrepo/internal/platform/atomicfile"
)

type liveSourceError struct{ err error }

func (e *liveSourceError) Error() string { return e.err.Error() }
func (e *liveSourceError) Unwrap() error { return e.err }

// Diagnostic state is owned by internal/live; these aliases keep the existing
// runnerengine call sites and tests on the same shape.
type liveChannelStatus = livesync.ChannelStatus
type liveStatus = livesync.Status

func (l *LiveSync) statusPath(id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(l.dir, "status-"+hex.EncodeToString(sum[:])+".json")
}

func (l *LiveSync) loadLiveStatus(id string) (liveStatus, error) {
	out := liveStatus{Version: 1, Lineage: id}
	raw, err := os.ReadFile(l.statusPath(id))
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	if err == nil && (out.Version != 1 || out.Lineage != id) {
		err = fmt.Errorf("diagnostic version or lineage mismatch")
	}
	return out, err
}

func (l *LiveSync) channelSnapshot(id string, size int64) (liveChannelStatus, liveChannelStatus, error) {
	p, d := liveChannelStatus{Pending: "none", SourceOffset: size}, liveChannelStatus{Pending: "none", SourceOffset: size}
	ps := livesync.ProjectionStore{Dir: l.dir}
	state, err := ps.LoadState(id)
	if err != nil {
		return p, d, err
	}
	p.AckOffset, p.Generation, p.GenerationKnown = state.Offset, state.Generation, true
	// A disabled channel has no pending work by definition: it never plans or
	// sends. Reporting leftovers from an older run would describe work this
	// Runner will not do, so only an enabled channel inspects its outbox.
	if l.projectionEnabled {
		_, _, pending, err := ps.LoadPending(id)
		if err != nil {
			return p, d, err
		}
		if pending {
			p.Pending = "unacknowledged"
		}
	}
	ledger, ok, err := (livesync.LedgerStore{Dir: l.dir}).Load(id)
	if err != nil {
		return p, d, err
	}
	if ok && ledger.LivePublished != "" {
		d.AckOffset, d.BaselineID = ledger.Offset, ledger.LivePublished
	} else {
		d.Pending = "baseline-required"
	}
	tasks, err := (livesync.TaskStore{Dir: filepath.Join(l.dir, "deltas")}).Load()
	if err != nil {
		return p, d, err
	}
	for _, task := range tasks {
		if task.SourceKey == id {
			d.Pending = "unacknowledged"
			break
		}
	}
	p.HasMore = l.projectionEnabled && (p.AckOffset < size || p.Pending == "unacknowledged")
	d.HasMore = d.AckOffset < size || d.Pending == "unacknowledged"
	return p, d, nil
}

func channelAdvanced(before, after liveChannelStatus) bool {
	if after.BaselineID != "" && after.BaselineID != before.BaselineID {
		return true
	}
	return after.Generation > before.Generation || (after.Generation == before.Generation && after.AckOffset > before.AckOffset)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// liveChannelErrors groups one pass's per-channel failures. A nil field means the
// channel reported no error in this pass; it does not mean an older error cleared.
type liveChannelErrors struct {
	canonical, projection, delta error
}

// liveStatusWrite is one diagnostics update for a lineage. Idle passes do not
// construct it at all, so a fast tick never reads cursors or rewrites status.
type liveStatusWrite struct {
	now              time.Time
	size             int64
	beforeProjection liveChannelStatus
	beforeDelta      liveChannelStatus
	errors           liveChannelErrors
	// canonicalSettled is true when a canonical step completed successfully in
	// this pass. canonicalPendingWork reports unsent canonical bodies or a
	// persisted canonical task at the end of the pass.
	canonicalSettled     bool
	canonicalPendingWork bool
}

// Only a newly committed ACK clears a channel error and emits recovery. Idle
// success is not recovery. Diagnostic IO failure cannot veto an already valid ACK.
// The canonical row owns canonical failures; the delta row mirrors one only while
// it blocks delta planning, marked by ErrorOrigin so that clearing never relies on
// matching the error text.
func (l *LiveSync) recordLiveStatus(id string, in liveStatusWrite) {
	status, err := l.loadLiveStatus(id)
	if err != nil {
		log.Printf("live diagnostic read failed (%s): %v", id, err)
		status = liveStatus{Version: 1, Lineage: id}
	}
	p, d, err := l.channelSnapshot(id, in.size)
	if err != nil {
		log.Printf("live diagnostic cursor read failed (%s): %v", id, err)
		return
	}
	update := func(name string, old, before, next liveChannelStatus, currentErr string) liveChannelStatus {
		next.LastAck, next.Error, next.ErrorOrigin = old.LastAck, old.Error, old.ErrorOrigin
		if channelAdvanced(before, next) {
			stamp := in.now.UTC()
			next.LastAck = &stamp
			if old.Error != "" && currentErr == "" {
				log.Printf("live %s resumed after ACK (%s): generation=%d offset=%d", name, id, next.Generation, next.AckOffset)
			}
			next.Error, next.ErrorOrigin = "", ""
		}
		if currentErr != "" {
			next.Error, next.ErrorOrigin = currentErr, ""
			if next.Error != old.Error {
				log.Printf("live %s pending (%s): %s", name, id, currentErr)
			}
		}
		return next
	}
	// Canonical has no upload cursor of its own. A previously reported canonical
	// error survives an idle or preparation-yield pass (canonicalErr nil there) and
	// clears only after a successful canonical step, or when nothing is left to
	// send. That prevents a 1s tick from erasing an unresolved budget/pause error.
	priorCanonical := status.Canonical
	canonical := liveChannelStatus{Pending: "none", SourceOffset: in.size}
	if l.canonicalTaskExists(id) {
		canonical.Pending, canonical.HasMore = "unacknowledged", true
	}
	canonical.Error, canonical.ErrorOrigin = priorCanonical.Error, priorCanonical.ErrorOrigin
	if text := errText(in.errors.canonical); text != "" {
		canonical.Error, canonical.ErrorOrigin = text, ""
	} else if in.canonicalSettled || !in.canonicalPendingWork {
		canonical.Error, canonical.ErrorOrigin = "", ""
	}
	if canonical.Error != "" {
		canonical.Pending, canonical.HasMore = "unacknowledged", true
	}
	status.Canonical = canonical
	if l.projectionEnabled {
		status.Projection = update("projection", status.Projection, in.beforeProjection, p, errText(in.errors.projection))
	} else {
		// A disabled channel never plans or sends, so drop any error, provenance and
		// timestamp left by an older run: diagnostics must not describe work this
		// Runner will not do. The durable cursor, if one exists, is still reported.
		p.Pending, p.HasMore, p.Error, p.ErrorOrigin, p.LastAck, p.BaselineID = "none", false, "", "", nil, ""
		status.Projection = p
	}
	deltaErr := errText(in.errors.delta)
	delta := update("delta", status.Delta, in.beforeDelta, d, deltaErr)
	switch {
	case deltaErr != "":
		// The delta's own failure owns the row.
		delta.ErrorOrigin = ""
	case status.Canonical.Error != "":
		// Canonical blocks delta planning; mirror the failure for operator
		// visibility, but keep canonical's ownership explicit.
		delta.Error, delta.ErrorOrigin = status.Canonical.Error, livesync.ErrorOriginCanonical
	case delta.ErrorOrigin == livesync.ErrorOriginCanonical:
		// Canonical recovered: its mirrored error clears without a delta ACK. A
		// genuine delta error (empty origin) is never cleared here.
		delta.Error, delta.ErrorOrigin = "", ""
	}
	status.Delta = delta
	raw, err := json.Marshal(status)
	if err == nil {
		err = atomicfile.Write(l.statusPath(id), raw)
	}
	if err != nil {
		log.Printf("live diagnostic write failed (%s): %v", id, err)
	}
}
