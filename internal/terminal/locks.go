package terminal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	records "agentrepo/internal/terminal/internal/records"
)

// Ticket #12 owns two locks:
//
//   - The data-directory lock (<data-dir>/server.lock) allows exactly one
//     service per data directory. app takes it before opening SQLite and
//     releases it after shutdown and database close.
//   - The per-copy lock (<data-dir>/launches/<lockKey>.lock) is owned by the
//     worker for its whole lifetime. The service only probes it and never holds
//     or releases a live worker's lock.
//
// Atomic reservation closes the TOCTOU window in the old implementation, where
// Launch probed and released the lock before writing the spec: N concurrent
// opens of one native copy could each pass. The service now creates
// <data-dir>/launches/<lockKey>.reserve with O_EXCL (under its mutex, and with the
// data-directory lock excluding a second service), writes the launch ID into it,
// and only then writes the spec and starts the worker.
const (
	// workerStartGrace is how long a spec without any worker-written state is
	// treated as opening. After it, a free session lock means the worker never
	// arrived: the launch is unknown, not restarted.
	workerStartGrace = 30 * time.Second
	// maxListedLaunches bounds GET /api/status. The registry keeps every launch
	// as history on disk, but the UI only needs the newest records; States
	// returns the newest maxListedLaunches oldest-first.
	MaxListedLaunches = 200
)

// observedLaunch overlays the worker-written state on a spec and applies the
// ticket #12 liveness rule. The rule is deliberately not time-based for a
// recorded opening/running status: as soon as the session lock is free the
// worker is gone, so the launch is unknown until the user confirms it.
//
// A state file whose status this build does not recognize (including an empty
// string) is unknown too. Defaulting it to opening used to make such a record
// permanently unacknowledgeable and unopenable.
func (m *Manager) observedLaunch(spec Spec, state State, stateExists bool) Launch {
	launch := launchFromSpec(spec, state)
	live := records.WorkerLockHeld(m.Dir, spec.SessionLockKey())
	switch {
	case !stateExists:
		// No worker report yet. A fresh spec may still be starting; an old one
		// whose worker never wrote anything is unknown.
		if live {
			launch.Status = StatusOpening
		} else if !spec.Created.IsZero() && time.Since(spec.Created) < workerStartGrace {
			launch.Status = StatusOpening
		} else {
			launch.Status = StatusUnknown
		}
	case !isRecognizedStatus(state.Status):
		launch.Status = StatusUnknown
	case state.Status == StatusOpening || state.Status == StatusRunning:
		// The last recorded state claims life, but the worker lock is the
		// authority. Free lock => the worker disappeared without exit evidence.
		if !live {
			launch.Status = StatusUnknown
		}
	}
	return launch
}

// isRecognizedStatus reports whether a worker-written status is one of the five
// protocol states this build understands.
func isRecognizedStatus(status string) bool {
	switch status {
	case StatusOpening, StatusRunning, StatusExited, StatusFailed, StatusUnknown:
		return true
	}
	return false
}

// isLiveStatus reports whether a launch still counts against the session: it
// may hold the session lock, or may hold it without proof (unknown). Only these
// records block a new open and survive the history cap.
func isLiveStatus(status string) bool {
	return status == StatusOpening || status == StatusRunning || status == StatusUnknown
}

// launchRecord is one registry entry: the spec, the worker-written state when
// present, and the effective launch derived from both.
type launchRecord struct {
	spec   Spec
	state  State
	launch Launch
	path   string
}

// launchRecords reads the whole launch registry once, oldest first. States, the
// duplicate-open guard and the cross-directory guard all share this walk, so the
// effective-status derivation cannot drift between them.
func (m *Manager) launchRecords() []launchRecord {
	entries, err := os.ReadDir(records.LaunchesDir(m.Dir))
	if err != nil {
		return nil
	}
	out := make([]launchRecord, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !hasJSONSuffix(entry.Name()) {
			continue
		}
		record, ok := m.readLaunchRecord(filepath.Join(records.LaunchesDir(m.Dir), entry.Name()))
		if !ok {
			continue
		}
		out = append(out, record)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].launch.Created.Equal(out[j].launch.Created) {
			return out[i].launch.ID < out[j].launch.ID
		}
		return out[i].launch.Created.Before(out[j].launch.Created)
	})
	return out
}

// readLaunchRecord reads one spec and overlays its state file. The second
// return value is false when the record cannot be read or parsed.
func (m *Manager) readLaunchRecord(path string) (launchRecord, bool) {
	spec, err := records.Read[Spec](path)
	if err != nil {
		return launchRecord{}, false
	}
	if spec.ID == "" {
		spec.ID = trimJSONSuffix(filepath.Base(path))
	}
	state, stateExists := readState(records.StatePathFor(path))
	return launchRecord{
		spec:   spec,
		state:  state,
		launch: m.observedLaunch(spec, state, stateExists),
		path:   path,
	}, true
}

// launchForID resolves one registered launch with the same liveness overlay.
// The second return value is false when no spec exists for id.
func (m *Manager) launchForID(id string) (Launch, bool) {
	record, ok := m.readLaunchRecord(filepath.Join(records.LaunchesDir(m.Dir), id+".json"))
	if !ok {
		return Launch{}, false
	}
	return record.launch, true
}

func readState(path string) (State, bool) {
	state, err := records.Read[State](path)
	if err != nil {
		return State{}, false
	}
	return state, true
}

// capLaunchHistory keeps every live launch and bounds only terminal history.
// The registry keeps every launch on disk; the status response stays small
// without ever hiding a running or unknown terminal.
func capLaunchHistory(out []Launch) []Launch {
	if len(out) <= MaxListedLaunches {
		return out
	}
	kept := make([]Launch, 0, len(out))
	terminal := 0
	for i := len(out) - 1; i >= 0; i-- {
		if isLiveStatus(out[i].Status) {
			kept = append(kept, out[i])
			continue
		}
		if terminal < MaxListedLaunches {
			terminal++
			kept = append(kept, out[i])
		}
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return kept
}

// blockingLaunch scans every launch record for the native copy and returns the one that
// must block a new open. Records whose worker reported a terminal state are
// history and never block. Caller holds m.mu.
func (m *Manager) blockingLaunch(spec Spec) (Launch, bool) {
	var newest Launch
	found := false
	for _, record := range m.launchRecords() {
		if !sameNativeCopy(record.spec, spec) || !isLiveStatus(record.launch.Status) {
			continue
		}
		if !found || record.launch.Created.After(newest.Created) {
			newest = record.launch
			found = true
		}
	}
	return newest, found
}

// blockingCWDLaunch applies the #12 / product rule that one native session has
// at most one effective executor even when the requesters compute different
// launch keys: a catalog session is keyed on (agent, native ID) while a new
// session is keyed on (agent, cwd). Once a new session's transcript lands, its
// launch record still carries an empty SessionID, so "继续会话" would otherwise
// start a second Agent on the same native session.
//
// A continued session is refused while a live new-session launch exists for the
// same agent and cwd; a new session is refused while any live launch exists for
// that agent and cwd. Caller holds m.mu.
func (m *Manager) blockingCWDLaunch(spec Spec) (Launch, bool) {
	var newest Launch
	found := false
	for _, record := range m.launchRecords() {
		other := record.spec
		if other.Agent != spec.Agent || !sameCWD(other.CWD, spec.CWD) || differentNativeHomes(other, spec) {
			continue
		}
		if !isLiveStatus(record.launch.Status) {
			continue
		}
		// Two different resumed sessions may legitimately share a directory;
		// only an unbound new-session launch conflicts with a resumed one.
		if spec.SessionID != "" && other.SessionID != "" {
			continue
		}
		if !found || record.launch.Created.After(newest.Created) {
			newest = record.launch
			found = true
		}
	}
	return newest, found
}

// sameCWD compares two already-normalized native working directories. Windows
// paths are case-insensitive; the displayed spelling is never changed.
func sameCWD(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func hasJSONSuffix(name string) bool {
	return len(name) > len(".json") && filepath.Ext(name) == ".json"
}

func trimJSONSuffix(name string) string {
	return name[:len(name)-len(".json")]
}

// sessionOpenEntry is the per-session-key single-flight lock plus the number of
// goroutines holding or waiting for it. Reference counting removes the entry
// when the last waiter releases it, so a long-lived service does not retain one
// mutex per session forever.
type sessionOpenEntry struct {
	mu   sync.Mutex
	refs int
}

// lockSessionOpen returns the release func for the session key's open lock and
// blocks until that key is free. The returned func must be called exactly once.
//
// Launch already holds m.mu for the registry checks, so concurrent calls cannot
// pass the reservation. This lock additionally makes the injected Open hook
// itself single-flight per native copy: a hook that blocks (a real process
// spawn) must never be entered twice for one session, and a caller that later
// opens outside the registry mutex still gets the same guarantee.
func (m *Manager) lockSessionOpen(key string) func() {
	m.openMu.Lock()
	if m.openLocks == nil {
		m.openLocks = map[string]*sessionOpenEntry{}
	}
	entry := m.openLocks[key]
	if entry == nil {
		entry = &sessionOpenEntry{}
		m.openLocks[key] = entry
	}
	entry.refs++
	m.openMu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		m.openMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(m.openLocks, key)
		}
		m.openMu.Unlock()
	}
}

// claimSession is the ticket #12 atomic reservation. Caller holds m.mu.
func (m *Manager) claimSession(spec Spec) error {
	// Keep validating the public catalog key even though home-scoped locks no
	// longer use it as their file name.
	if _, err := records.ReservationPath(m.Dir, spec.Key); err != nil {
		return err
	}
	key, id, created := spec.SessionLockKey(), spec.ID, spec.Created
	reservePath, err := records.ReservationPath(m.Dir, key)
	if err != nil {
		return err
	}

	// A worker that vanished without exit evidence leaves an unknown record and,
	// after a Runner crash, a stale reservation. Both would otherwise wedge the
	// session forever with no Hub-side way to confirm the death. The worker lock
	// is the authority: a free lock beyond the startup grace window means no
	// worker is driving the copy, and the native probe already ran, so a live
	// Agent would still be fenced by its own native lock.
	if err := m.reclaimVanishedLocked(spec); err != nil {
		return err
	}
	// Existing registry records block first: this also covers launches written
	// before reservations existed and records seeded by hand.
	if blocking, ok := m.blockingLaunch(spec); ok {
		return conflictFor(blocking, "此会话已在 AgentRepo 中打开，未重复启动")
	}
	// A different key can still address the same native session: a new-session
	// launch is keyed on (agent, cwd) and a resumed one on (agent, native ID).
	// #12 and the product rule allow only one effective executor per session,
	// so a live launch in the same native directory blocks both directions.
	if blocking, ok := m.blockingCWDLaunch(spec); ok {
		if spec.SessionID == "" {
			return conflictFor(blocking, "该目录已有由 AgentRepo 打开的终端；请先关闭或退出那个终端，再新建会话")
		}
		return conflictFor(blocking, "该目录中已有由 AgentRepo 新建的会话终端正在运行；请先关闭或退出那个终端，再继续此会话")
	}
	// A live worker with no readable record still owns the key.
	if records.WorkerLockHeld(m.Dir, key) || m.unattributedLegacyLock(spec) {
		return Launchf("此会话已在 AgentRepo 终端中运行，未重复启动；请先退出原终端或确认其状态")
	}

	for attempt := 0; attempt < 2; attempt++ {
		existing, exists, err := records.ReadReservation(reservePath)
		if err != nil {
			// A truncated claim file can only be left by a crash between the
			// exclusive create and the content write, i.e. before any spec or
			// worker existed. Reclaim it instead of wedging the session.
			existing, exists = records.Reservation{}, true
		}
		if exists {
			if existing.ID != "" {
				if launch, ok := m.launchForID(existing.ID); ok {
					if launch.Status == StatusOpening || launch.Status == StatusRunning || launch.Status == StatusUnknown {
						return conflictFor(launch, "此会话已在 AgentRepo 中打开，未重复启动")
					}
				}
			}
			if err := os.Remove(reservePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("无法清理过期的启动预留：%w", err)
			}
		}

		file, err := os.OpenFile(reservePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return fmt.Errorf("无法预留会话启动：%w", err)
		}
		if err := records.WriteReservationFile(file, records.Reservation{ID: id, Key: key, Created: created}); err != nil {
			_ = os.Remove(reservePath)
			return fmt.Errorf("无法写入会话启动预留：%w", err)
		}
		return nil
	}
	return Launchf("启动预留发生冲突，请稍后重试")
}

// releaseReservation removes this launch's claim, and only this launch's claim.
func (m *Manager) releaseReservation(key, id string) {
	reservePath, err := records.ReservationPath(m.Dir, key)
	if err != nil {
		return
	}
	existing, exists, err := records.ReadReservation(reservePath)
	if err != nil || !exists || existing.ID != id {
		return
	}
	_ = os.Remove(reservePath)
}

// Acknowledge clears an unknown (or already terminal) launch so its session can
// be opened again. It never touches a live worker: a launch whose session lock
// is still held is refused, and this function holds no process or PTY handle.
func (m *Manager) Acknowledge(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !validLaunchID(id) {
		return Launchf("终端记录 ID 无效")
	}
	specPath := filepath.Join(records.LaunchesDir(m.Dir), id+".json")
	spec, err := records.Read[Spec](specPath)
	if errors.Is(err, os.ErrNotExist) {
		return &LaunchError{Message: "找不到要确认的终端记录", NotFound: true}
	}
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return fmt.Errorf("无法读取终端启动登记：%w", err)
		}
		return fmt.Errorf("终端启动登记已损坏：%w", err)
	}
	state, stateExists := readState(records.StatePathFor(specPath))
	launch := m.observedLaunch(spec, state, stateExists)
	// The state file is not the authority on whether the worker is alive: a
	// worker can still hold the session lock after writing exited/failed. Probe
	// the lock itself so acknowledging can never release a live reservation.
	if records.WorkerLockHeld(m.Dir, spec.SessionLockKey()) || m.unattributedLegacyLock(spec) {
		return &LaunchError{
			Message:  "原终端仍在运行，不能解除；请先退出原生 Agent 窗口",
			LaunchID: id,
			Status:   launch.Status,
		}
	}
	if launch.Status == StatusOpening || launch.Status == StatusRunning {
		return &LaunchError{
			Message:  "原终端仍在运行，不能解除；请先退出原生 Agent 窗口",
			LaunchID: id,
			Status:   launch.Status,
		}
	}

	created := spec.Created
	if !state.Created.IsZero() {
		created = state.Created
	}
	cleared := State{
		ID:      spec.ID,
		Key:     spec.Key,
		Agent:   spec.Agent,
		CWD:     spec.CWD,
		Status:  StatusExited,
		Created: created,
		Updated: time.Now().UTC(),
	}
	if err := records.Write(records.StatePathFor(specPath), cleared); err != nil {
		return fmt.Errorf("无法更新终端状态：%w", err)
	}
	if reservePath, err := records.ReservationPath(m.Dir, spec.SessionLockKey()); err == nil {
		if existing, exists, readErr := records.ReadReservation(reservePath); readErr == nil && exists && existing.ID == id {
			if removeErr := os.Remove(reservePath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return fmt.Errorf("无法解除会话启动预留：%w", removeErr)
			}
		}
	}
	return nil
}
