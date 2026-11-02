package records

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

// sessionKeyPattern restricts keys to the shapes the catalog produces
// (sha256 hex or new-<agent>-<hex>). Keys become file names, so anything with a
// separator or wildcard is rejected instead of being sanitised.
var sessionKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)

// reservation is the atomic claim for one opening launch. Its file is created
// with O_EXCL before the spec exists; a reader can therefore distinguish "no
// claim" from "claim in progress".
type Reservation struct {
	ID      string    `json:"id"`
	Key     string    `json:"key"`
	Created time.Time `json:"created"`
}

func LaunchesDir(dataDir string) string {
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
		return "", fmt.Errorf("会话标识无效，无法加锁：%s", key)
	}
	return filepath.Join(launches, key+".lock"), nil
}

func lockPath(dataDir, key string) (string, error) {
	return lockPathIn(LaunchesDir(dataDir), key)
}

func ReservationPath(dataDir, key string) (string, error) {
	if !validSessionKey(key) {
		return "", fmt.Errorf("会话标识无效，无法启动：%s", key)
	}
	return filepath.Join(LaunchesDir(dataDir), key+".reserve"), nil
}

// readReservation reads one reservation. A zero record with exists=true means
// the claim file was created but its content never landed (the process crashed
// before any spec/worker existed), which callers may safely reclaim.
func ReadReservation(path string) (Reservation, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Reservation{}, false, nil
	}
	if err != nil {
		return Reservation{}, false, err
	}
	if len(data) == 0 {
		return Reservation{}, true, nil
	}
	var record Reservation
	if err := json.Unmarshal(data, &record); err != nil {
		return Reservation{}, true, err
	}
	return record, true, nil
}

// writeReservationFile fills a claim file that was already created with
// O_EXCL. An empty file is a valid "claim in progress" state, so truncating it
// after the exclusive create can never expose a half-written JSON document to a
// process that is allowed to read it.
func WriteReservationFile(file *os.File, record Reservation) error {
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
func WorkerLockHeld(dataDir, key string) bool {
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
func HoldSessionLock(key, specPath string) (*flock.Flock, error) {
	path, err := lockPathIn(filepath.Dir(specPath), key)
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

func ReleaseSessionLock(lock *flock.Flock) {
	if lock == nil {
		return
	}
	_ = lock.Unlock()
	_ = lock.Close()
}

// statePathFor maps <id>.json to <id>.state, the worker-owned status file.
func StatePathFor(specPath string) string {
	return strings.TrimSuffix(specPath, filepath.Ext(specPath)) + ".state"
}

func EndpointPathFor(specPath string) string {
	return strings.TrimSuffix(specPath, filepath.Ext(specPath)) + ".endpoint"
}
