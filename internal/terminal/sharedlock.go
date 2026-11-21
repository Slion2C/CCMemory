package terminal

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

// ownerModeLocal and ownerModeRunner name the AgentRepo process that holds a
// shared native-session lock. A machine can run Local and Hub+Runner side by
// side over the same native homes, so the two data directories need one shared
// fence: the messages name the holder instead of blaming an unnamed client.
const (
	OwnerModeLocal  = "local"
	OwnerModeRunner = "runner"
)

// sharedOwner is written inside a held shared lock. It is descriptive only: the
// OS lock is the authority on whether a session is in use, because a crashed
// holder releases the lock while a stale file may remain.
type sharedOwner struct {
	Mode      string    `json:"mode"`
	Agent     string    `json:"agent"`
	SessionID string    `json:"sessionId,omitempty"`
	CWD       string    `json:"cwd"`
	Home      string    `json:"home"`
	LaunchID  string    `json:"launchId"`
	PID       int       `json:"pid"`
	Created   time.Time `json:"created"`
}

func sharedLockPath(dir, lockKey string) string {
	return filepath.Join(dir, lockKey+".lock")
}

func sharedOwnerPath(dir, lockKey string) string {
	return filepath.Join(dir, lockKey+".owner.json")
}

// ProbeSharedLock reports the holder of one native copy across AgentRepo
// instances. It returns ok=false when the session is free, including the case
// where an owner file survived a crash: only a lock that is actually held
// counts, so a dead holder can never wedge a session.
func ProbeSharedLock(dir, lockKey string) (owner sharedOwner, held bool) {
	if dir == "" || lockKey == "" {
		return sharedOwner{}, false
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return sharedOwner{}, false
	}
	lock := flock.New(sharedLockPath(dir, lockKey))
	acquired, err := lock.TryLock()
	if err != nil {
		// An unreadable lock cannot prove a holder; never guess "busy".
		_ = lock.Close()
		return sharedOwner{}, false
	}
	if acquired {
		_ = lock.Unlock()
		_ = lock.Close()
		return sharedOwner{}, false
	}
	_ = lock.Close()
	raw, err := os.ReadFile(sharedOwnerPath(dir, lockKey))
	if err != nil {
		return sharedOwner{}, true
	}
	var value sharedOwner
	if err := json.Unmarshal(raw, &value); err != nil {
		return sharedOwner{}, true
	}
	return value, true
}

// HoldSharedLock is the worker side of the cross-instance fence. The lock lives
// for the whole Agent lifetime; the owner file is descriptive and is removed on
// release. A failure here means another AgentRepo instance already runs this
// native copy, and the caller must not start the Agent.
func HoldSharedLock(dir, lockKey string, owner sharedOwner) (*flock.Flock, error) {
	if dir == "" || lockKey == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock := flock.New(sharedLockPath(dir, lockKey))
	acquired, err := lock.TryLock()
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	if !acquired {
		_ = lock.Close()
		return nil, errors.New(holderMessage(probeOwner(dir, lockKey)))
	}
	raw, err := json.Marshal(owner)
	if err != nil {
		_ = lock.Unlock()
		_ = lock.Close()
		return nil, err
	}
	if err := writeOwnerFile(sharedOwnerPath(dir, lockKey), raw); err != nil {
		_ = lock.Unlock()
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

// ReleaseSharedLock releases the lock and clears the descriptive record.
func ReleaseSharedLock(lock *flock.Flock, dir, lockKey string) {
	if lock == nil {
		return
	}
	_ = lock.Unlock()
	_ = lock.Close()
	if dir != "" && lockKey != "" {
		_ = os.Remove(sharedOwnerPath(dir, lockKey))
	}
}

func probeOwner(dir, lockKey string) sharedOwner {
	raw, err := os.ReadFile(sharedOwnerPath(dir, lockKey))
	if err != nil {
		return sharedOwner{}
	}
	var value sharedOwner
	if json.Unmarshal(raw, &value) != nil {
		return sharedOwner{}
	}
	return value
}

// writeOwnerFile writes the descriptive record atomically so a concurrent probe
// never reads a partial document.
func writeOwnerFile(path string, raw []byte) error {
	temp := path + ".tmp"
	if err := os.WriteFile(temp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return err
	}
	return nil
}

// holderMessage names the instance that owns a native session, so the operator
// knows which terminal to close instead of hunting an unnamed "client".
func holderMessage(owner sharedOwner) string {
	switch owner.Mode {
	case OwnerModeLocal:
		return "此会话正在本机 AgentRepo 本地模式中运行；请先在本地终端停止，再在这里启动"
	case OwnerModeRunner:
		return "此会话正在本机 Hub Runner 中运行；请先在 Hub 页面停止，再在本地继续"
	default:
		return "此会话已在另一个 AgentRepo 实例中运行；请先停止那个终端再重试"
	}
}

// sharedConflictMessage is used before a worker exists: the blocking owner is
// read from the shared record, never inferred.
func sharedConflictMessage(owner sharedOwner) string {
	if owner.Mode == "" {
		return holderMessage(sharedOwner{})
	}
	return holderMessage(owner)
}

// sameSharedHome compares native homes the way Windows compares paths.
func sameSharedHome(a, b string) bool {
	return strings.EqualFold(a, b)
}
