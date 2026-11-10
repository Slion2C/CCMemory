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

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner/livesync"
)

type liveSourceError struct{ err error }

func (e *liveSourceError) Error() string { return e.err.Error() }
func (e *liveSourceError) Unwrap() error { return e.err }

// Diagnostic state is not an upload cursor or a user-facing real-time API.
// SourceOffset is observed source size; HasMore means unacknowledged source bytes
// or a pending sender task, never the Hub API's page.hasMore pagination field.
type liveChannelStatus struct {
	Pending         string     `json:"pending"`
	LastAck         *time.Time `json:"lastAck,omitempty"`
	AckOffset       int64      `json:"ackOffset"`
	SourceOffset    int64      `json:"sourceOffset"`
	Generation      int64      `json:"generation"`
	GenerationKnown bool       `json:"generationKnown"`
	BaselineID      string     `json:"baselineId,omitempty"`
	HasMore         bool       `json:"hasMore"`
	Error           string     `json:"error,omitempty"`
}

type liveStatus struct {
	Version    int               `json:"version"`
	Lineage    string            `json:"lineage"`
	Projection liveChannelStatus `json:"projection"`
	Delta      liveChannelStatus `json:"delta"`
}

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
	_, _, pending, err := ps.LoadPending(id)
	if err != nil {
		return p, d, err
	}
	if pending {
		p.Pending = "unacknowledged"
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
	p.HasMore = p.AckOffset < size || p.Pending == "unacknowledged"
	d.HasMore = d.AckOffset < size || d.Pending == "unacknowledged"
	return p, d, nil
}

func channelAdvanced(before, after liveChannelStatus) bool {
	if after.BaselineID != "" && after.BaselineID != before.BaselineID {
		return true
	}
	return after.Generation > before.Generation || (after.Generation == before.Generation && after.AckOffset > before.AckOffset)
}

// Only a newly committed ACK clears a channel error and emits recovery. Idle
// success is not recovery. Diagnostic IO failure cannot veto an already valid ACK.
func (l *LiveSync) recordLiveStatus(id string, now time.Time, size int64, beforeP, beforeD liveChannelStatus, projErr, deltaErr error) {
	status, err := l.loadLiveStatus(id)
	if err != nil {
		log.Printf("live diagnostic read failed (%s): %v", id, err)
		status = liveStatus{Version: 1, Lineage: id}
	}
	p, d, err := l.channelSnapshot(id, size)
	if err != nil {
		log.Printf("live diagnostic cursor read failed (%s): %v", id, err)
		return
	}
	update := func(name string, old, before, next liveChannelStatus, currentErr error) liveChannelStatus {
		next.LastAck, next.Error = old.LastAck, old.Error
		if channelAdvanced(before, next) {
			stamp := now.UTC()
			next.LastAck = &stamp
			if old.Error != "" && currentErr == nil {
				log.Printf("live %s resumed after ACK (%s): generation=%d offset=%d", name, id, next.Generation, next.AckOffset)
			}
			next.Error = ""
		}
		if currentErr != nil {
			next.Error = currentErr.Error()
			if next.Error != old.Error {
				log.Printf("live %s pending (%s): %v", name, id, currentErr)
			}
		}
		return next
	}
	status.Projection = update("projection", status.Projection, beforeP, p, projErr)
	status.Delta = update("delta", status.Delta, beforeD, d, deltaErr)
	raw, err := json.Marshal(status)
	if err == nil {
		err = atomicfile.Write(l.statusPath(id), raw)
	}
	if err != nil {
		log.Printf("live diagnostic write failed (%s): %v", id, err)
	}
}
