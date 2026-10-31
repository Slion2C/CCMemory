package terminal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/gofrs/flock"
)

// Ticket #12 owns two locks:
//
//   - The data-directory lock (<data-dir>/server.lock) allows exactly one
//     service per data directory. Manager.New takes it and Manager.Close (or
//     process exit) releases it.
//   - The per-session lock (<data-dir>/launches/<key>.lock) is owned by the
//     worker for its whole lifetime. The service only probes it and never holds
//     or releases a live worker's lock.
//
// Atomic reservation closes the TOCTOU window in the old implementation, where
// Launch probed and released the lock before writing the spec: N concurrent
// opens of one key could each pass. The service now creates
// <data-dir>/launches/<key>.reserve with O_EXCL (under its mutex, and with the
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
	maxListedLaunches = 200
)

// sessionKeyPattern restricts keys to the shapes the catalog produces
// (sha256 hex or new-<agent>-<hex>). Keys become file names, so anything with a
// separator or wildcard is rejected instead of being sanitised.
var sessionKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)

// reservation is the atomic claim for one opening launch. Its file is created
// with O_EXCL before the spec exists; a reader can therefore distinguish "no
// claim" from "claim in progress".
type reservation struct {
	ID      string    `json:"id"`
	Key     string    `json:"key"`
	Created time.Time `json:"created"`
}

func launchesDir(dataDir string) string {
	return filepath.Join(dataDir, "launches")
}

func validSessionKey(key string) bool {
	return sessionKeyPattern.MatchString(key)
}

// lockPathIn names the per-session worker lock inside an existing launches
// directory. The worker calls it with filepath.Dir(specPath); the service with
// <data-dir>/launches.
func lockPathIn(launches string, key string) (string, error) {
	if !validSessionKey(key) {
		return "", launchf("会话标识无效，无法加锁：%s", key)
	}
	return filepath.Join(launches, key+".lock"), nil
}

func lockPath(dataDir, key string) (string, error) {
	return lockPathIn(launchesDir(dataDir), key)
}

func reservationPath(dataDir, key string) (string, error) {
	if !validSessionKey(key) {
		return "", launchf("会话标识无效，无法启动：%s", key)
	}
	return filepath.Join(launchesDir(dataDir), key+".reserve"), nil
}

// readReservation reads one reservation. A zero record with exists=true means
// the claim file was created but its content never landed (the process crashed
// before any spec/worker existed), which callers may safely reclaim.
func readReservation(path string) (reservation, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return reservation{}, false, nil
	}
	if err != nil {
		return reservation{}, false, err
	}
	if len(data) == 0 {
		return reservation{}, true, nil
	}
	var record reservation
	if err := json.Unmarshal(data, &record); err != nil {
		return reservation{}, true, err
	}
	return record, true, nil
}

// writeReservationFile fills a claim file that was already created with
// O_EXCL. An empty file is a valid "claim in progress" state, so truncating it
// after the exclusive create can never expose a half-written JSON document to a
// process that is allowed to read it.
func writeReservationFile(file *os.File, record reservation) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}

// workerLockHeld reports whether a worker process currently owns the session
// lock. It probes by trying to acquire the lock and immediately releasing it;
// the service never keeps a live worker's lock.
func workerLockHeld(dataDir, key string) bool {
	path, err := lockPath(dataDir, key)
	if err != nil {
		return false
	}
	return lockHeldAt(path)
}

func lockHeldAt(path string) bool {
	// Do not create lock files for every historical launch while polling
	// status: a key without a lock file has no worker by definition.
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false
		}
		return false
	}
	lock := flock.New(path)
	held, err := lock.TryLock()
	if err != nil {
		// An unreadable lock file is treated as absent; a launch whose lock
		// cannot even be opened is reported from its state file.
		return false
	}
	if held {
		_ = lock.Unlock()
	}
	_ = lock.Close()
	return !held
}

// holdSessionLock is the worker side: claim the per-session lock for the whole
// lifetime of the PTY and Agent process. In-process it is held by a different
// open file description than the service's probe, so the probe correctly sees
// the worker.
func holdSessionLock(spec Spec, specPath string) (*flock.Flock, error) {
	path, err := lockPathIn(filepath.Dir(specPath), spec.Key)
	if err != nil {
		return nil, err
	}
	lock := flock.New(path)
	held, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("无法获取会话锁：%w", err)
	}
	if !held {
		return nil, errors.New("此会话已有 AgentRepo 终端在运行，未重复启动；请先退出原终端")
	}
	return lock, nil
}

func releaseSessionLock(lock *flock.Flock) {
	if lock == nil {
		return
	}
	_ = lock.Unlock()
	_ = lock.Close()
}

// observedLaunch overlays the worker-written state on a spec and applies the
// ticket #12 liveness rule. The rule is deliberately not time-based for a
// recorded opening/running status: as soon as the session lock is free the
// worker is gone, so the launch is unknown until the user confirms it.
func (m *Manager) observedLaunch(spec Spec, state State, stateExists bool) Launch {
	launch := launchFromSpec(spec, state)
	live := workerLockHeld(m.Dir, spec.Key)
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
	case state.Status == StatusOpening || state.Status == StatusRunning:
		// The last recorded state claims life, but the worker lock is the
		// authority. Free lock => the worker disappeared without exit evidence.
		if !live {
			launch.Status = StatusUnknown
		}
	}
	return launch
}

// launchForID resolves one registered launch with the same liveness overlay.
// The second return value is false when no spec exists for id.
func (m *Manager) launchForID(id string) (Launch, bool) {
	specPath := filepath.Join(launchesDir(m.Dir), id+".json")
	data, err := os.ReadFile(specPath)
	if err != nil {
		return Launch{}, false
	}
	var spec Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return Launch{}, false
	}
	if spec.ID == "" {
		spec.ID = id
	}
	state, stateExists := readState(statePathFor(specPath))
	return m.observedLaunch(spec, state, stateExists), true
}

func readState(path string) (State, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return State{}, false
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, false
	}
	return state, true
}

// blockingLaunch scans every launch record for key and returns the one that
// must block a new open. Records whose worker reported a terminal state are
// history and never block. Caller holds m.mu.
func (m *Manager) blockingLaunch(key string) (Launch, bool) {
	entries, err := os.ReadDir(launchesDir(m.Dir))
	if err != nil {
		return Launch{}, false
	}
	var newest Launch
	found := false
	for _, entry := range entries {
		if entry.IsDir() || !hasJSONSuffix(entry.Name()) {
			continue
		}
		path := filepath.Join(launchesDir(m.Dir), entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var spec Spec
		if err := json.Unmarshal(data, &spec); err != nil || spec.Key != key {
			continue
		}
		if spec.ID == "" {
			spec.ID = trimJSONSuffix(entry.Name())
		}
		state, stateExists := readState(statePathFor(path))
		launch := m.observedLaunch(spec, state, stateExists)
		if launch.Status != StatusOpening && launch.Status != StatusRunning && launch.Status != StatusUnknown {
			continue
		}
		if !found || launch.Created.After(newest.Created) {
			newest = launch
			found = true
		}
	}
	return newest, found
}

func hasJSONSuffix(name string) bool {
	return len(name) > len(".json") && filepath.Ext(name) == ".json"
}

func trimJSONSuffix(name string) string {
	return name[:len(name)-len(".json")]
}

// claimSession is the ticket #12 atomic reservation. Caller holds m.mu.
func (m *Manager) claimSession(key, id string, created time.Time) error {
	reservePath, err := reservationPath(m.Dir, key)
	if err != nil {
		return err
	}

	// Existing registry records block first: this also covers launches written
	// before reservations existed and records seeded by hand.
	if blocking, ok := m.blockingLaunch(key); ok {
		return conflictFor(blocking, "此会话已在 AgentRepo 中打开，未重复启动")
	}
	// A live worker with no readable record still owns the key.
	if workerLockHeld(m.Dir, key) {
		return launchf("此会话已在 AgentRepo 终端中运行，未重复启动；请先退出原终端或确认其状态")
	}

	for attempt := 0; attempt < 2; attempt++ {
		existing, exists, err := readReservation(reservePath)
		if err != nil {
			// A truncated claim file can only be left by a crash between the
			// exclusive create and the content write, i.e. before any spec or
			// worker existed. Reclaim it instead of wedging the session.
			existing, exists = reservation{}, true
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
		if err := writeReservationFile(file, reservation{ID: id, Key: key, Created: created}); err != nil {
			_ = os.Remove(reservePath)
			return fmt.Errorf("无法写入会话启动预留：%w", err)
		}
		return nil
	}
	return launchf("启动预留发生冲突，请稍后重试")
}

// releaseReservation removes this launch's claim, and only this launch's claim.
func (m *Manager) releaseReservation(key, id string) {
	reservePath, err := reservationPath(m.Dir, key)
	if err != nil {
		return
	}
	existing, exists, err := readReservation(reservePath)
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
		return launchf("终端记录 ID 无效")
	}
	specPath := filepath.Join(launchesDir(m.Dir), id+".json")
	data, err := os.ReadFile(specPath)
	if errors.Is(err, os.ErrNotExist) {
		return &LaunchError{Message: "找不到要确认的终端记录", NotFound: true}
	}
	if err != nil {
		return fmt.Errorf("无法读取终端启动登记：%w", err)
	}
	var spec Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return fmt.Errorf("终端启动登记已损坏：%w", err)
	}
	state, stateExists := readState(statePathFor(specPath))
	launch := m.observedLaunch(spec, state, stateExists)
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
	clearedData, err := json.Marshal(cleared)
	if err != nil {
		return err
	}
	if err := writeAtomic(statePathFor(specPath), clearedData); err != nil {
		return fmt.Errorf("无法更新终端状态：%w", err)
	}
	if reservePath, err := reservationPath(m.Dir, spec.Key); err == nil {
		if existing, exists, readErr := readReservation(reservePath); readErr == nil && exists && existing.ID == id {
			if removeErr := os.Remove(reservePath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return fmt.Errorf("无法解除会话启动预留：%w", removeErr)
			}
		}
	}
	return nil
}
