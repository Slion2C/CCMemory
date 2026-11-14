package terminal

import (
	"fmt"
	"path/filepath"

	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal/internal/records"
)

// Session bindings are separate from the worker spec. The worker continues to
// hold its original new-* lock for its full lifetime; discovery never renames
// that lock or changes the command of a live process.
func (m *Manager) readBinding(id string) (sessions.Session, error) {
	return records.Read[sessions.Session](filepath.Join(records.LaunchesDir(m.Dir), id+".binding"))
}

// BindSession records one unambiguous post-launch transcript once. Identity is
// immutable after binding, including after service restarts.
func (m *Manager) BindSession(id string, item sessions.Session) error {
	return m.bind(id, item, false)
}

// BindSessionFromHook records a binding reported by the Agent itself (a
// SessionStart hook). The Agent naming its own session is authoritative, so the
// pre-launch exclusion snapshot and the discovery requirement do not apply;
// every other context check still does.
func (m *Manager) BindSessionFromHook(id string, item sessions.Session) error {
	return m.bind(id, item, true)
}

func (m *Manager) bind(id string, item sessions.Session, trusted bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !validLaunchID(id) {
		return Launchf("无效的终端 ID")
	}
	spec, err := records.Read[Spec](filepath.Join(records.LaunchesDir(m.Dir), id+".json"))
	if err != nil {
		return err
	}
	if item.Key == "" || item.ID == "" || item.Agent != spec.Agent || !sameCWD(filepath.Clean(item.CWD), spec.CWD) ||
		!sameCWD(filepath.Clean(item.Home), filepath.Clean(spec.Home)) {
		return Launchf("原生会话与启动上下文不一致")
	}
	if spec.SessionID != "" {
		if spec.SessionID == item.ID && spec.Key == item.Key {
			return nil
		}
		return Launchf("已恢复的终端不能绑定到另一会话")
	}
	if !trusted {
		if !spec.DiscoveryReady {
			return Launchf("启动前没有会话快照，无法安全自动绑定")
		}
		for _, known := range spec.KnownSessionIDs {
			if known == item.ID {
				return Launchf("不能将启动前已存在的会话绑定到新终端")
			}
		}
	}
	if old, err := m.readBinding(id); err == nil {
		if old.Key == item.Key && old.ID == item.ID {
			return nil
		}
		return Launchf("终端已绑定另一原生会话")
	}
	// Store only the identity: native file/home handles are resolved from the
	// authorized catalog on every request, rather than persisted public JSON.
	binding := sessions.Session{Key: item.Key, ID: item.ID, Agent: item.Agent}
	if err := records.Write(filepath.Join(records.LaunchesDir(m.Dir), id+".binding"), binding); err != nil {
		return fmt.Errorf("无法持久化原生会话绑定：%w", err)
	}
	return nil
}
