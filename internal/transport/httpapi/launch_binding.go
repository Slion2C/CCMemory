package httpapi

import (
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"agentrepo/internal/auth"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
)

// hookActivityTTL bounds how long a hook-reported activity is trusted. After
// it, transcript inference takes over: a hook stream that stopped reporting
// (Agent crash, hook removed) must not leave a launch stuck as "running".
const hookActivityTTL = 15 * time.Second

func needsNativeBinding(launch terminal.Launch) bool {
	return (launch.Key == "" || strings.HasPrefix(launch.Key, "new-")) &&
		launch.NativeSessionID == "" && launch.DiscoveryReady &&
		(launch.Status == terminal.StatusRunning || launch.Status == terminal.StatusOpening)
}

// needsHookBinding reports a launch the Agent itself has already named but the
// service has not resolved to a catalog row yet.
func needsHookBinding(launch terminal.Launch) bool {
	return (launch.Key == "" || strings.HasPrefix(launch.Key, "new-")) &&
		launch.NativeSessionID != "" &&
		(launch.Status == terminal.StatusRunning || launch.Status == terminal.StatusOpening)
}

// bindLaunches resolves new-* launches. An Agent-reported SessionStart is
// authoritative; otherwise the pre-launch exclusion snapshot decides, and a
// directory or mtime alone is never an identity.
func (s *Server) bindLaunches(_ *http.Request, launches []terminal.Launch) []terminal.Launch {
	if s.Terminal == nil || len(launches) == 0 {
		return launches
	}
	s.bindingMu.Lock()
	defer s.bindingMu.Unlock()
	needList := false
	for _, launch := range launches {
		needList = needList || needsNativeBinding(launch) || needsHookBinding(launch)
	}
	var items []sessions.Session
	if needList {
		// New native transcripts are not in the startup catalog. Refresh only
		// while a managed launch awaits discovery, at most once every two seconds
		// across all browser tabs.
		if time.Since(s.lastBindingScan) >= 2*time.Second {
			if _, _, err := s.directory().Refresh(); err != nil {
				return launches
			}
			s.lastBindingScan = time.Now()
		}
		var err error
		items, _, err = s.directory().List()
		if err != nil {
			return launches
		}
	}
	binder, canBind := s.Terminal.(SessionBinder)
	for i := range launches {
		launch := &launches[i]
		if needsHookBinding(*launch) && canBind {
			if match, ok := sessionByNativeID(items, *launch); ok {
				if err := binder.BindSessionFromHook(launch.ID, match); err == nil {
					launch.Key = match.Key
				}
			}
		}
		if needsNativeBinding(*launch) && canBind {
			if match, ok := matchLaunchSession(items, *launch); ok {
				if err := binder.BindSession(launch.ID, match); err == nil {
					launch.Key = match.Key
					launch.NativeSessionID = match.ID
				}
			}
		}
		if launch.Key == "" || strings.HasPrefix(launch.Key, "new-") {
			continue
		}
		session, found, err := s.directory().Get(launch.Key)
		if err != nil || !found || (launch.NativeSessionID != "" && launch.NativeSessionID != session.ID) {
			continue
		}
		launch.NativeSessionID = session.ID
		launch.TranscriptPath = session.File
		// A fresh hook report is authoritative; inference only fills the gap.
		if launch.Activity != "" && time.Since(launch.ActivityUpdatedAt) < hookActivityTTL {
			continue
		}
		if s.Activity != nil {
			if state, err := s.Activity.TurnState(session); err == nil {
				// Keep the hook's timestamp: stamping the inference as "now"
				// would make the next status poll treat an inferred value as a
				// fresh hook report and stop re-deriving it.
				launch.Activity = string(state)
			}
		}
	}
	return launches
}

// sessionByNativeID finds the catalog row a hook-named session maps to, in the
// exact native home the launch runs with.
func sessionByNativeID(items []sessions.Session, launch terminal.Launch) (sessions.Session, bool) {
	for _, item := range items {
		if item.Agent == launch.Agent && item.ID == launch.NativeSessionID &&
			item.Key != "" && !item.Hidden && sameNativePath(item.Home, launch.Home) {
			return item, true
		}
	}
	return sessions.Session{}, false
}

func (s *Server) filterLaunches(r *http.Request, launches []terminal.Launch) ([]terminal.Launch, error) {
	repos, limited := s.scope(r)
	if !limited || auth.FullAccess(repos) {
		return launches, nil
	}
	visible := make([]terminal.Launch, 0, len(launches))
	for _, launch := range launches {
		ok, err := s.launchVisible(r, launch)
		if err != nil {
			return nil, err
		}
		if ok {
			visible = append(visible, launch)
		}
	}
	return visible, nil
}

// A candidate must be new since this launch, in the exact native home and cwd,
// absent from the startup snapshot, and unique. Never pick the most recent of
// multiple candidates: that can show one conversation while typing into another.
func matchLaunchSession(items []sessions.Session, launch terminal.Launch) (sessions.Session, bool) {
	if !launch.DiscoveryReady || launch.Agent == "" || launch.CWD == "" || launch.Created.IsZero() {
		return sessions.Session{}, false
	}
	known := make(map[string]bool, len(launch.KnownSessionIDs))
	for _, id := range launch.KnownSessionIDs {
		known[id] = true
	}
	var candidate sessions.Session
	for _, item := range items {
		if item.Agent != launch.Agent || !sameNativePath(item.CWD, launch.CWD) ||
			!sameNativePath(item.Home, launch.Home) || known[item.ID] || item.ID == "" ||
			item.Key == "" || item.Hidden || item.Updated.Before(launch.Created) {
			continue
		}
		if candidate.Key != "" {
			return sessions.Session{}, false
		}
		candidate = item
	}
	return candidate, candidate.Key != ""
}

func sameNativePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	cleanedA, cleanedB := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(cleanedA, cleanedB)
	}
	return cleanedA == cleanedB
}
