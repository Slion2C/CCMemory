package httpapi

import (
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	auth "agentrepo/internal/auth"
	sessions "agentrepo/internal/sessions"
	terminal "agentrepo/internal/terminal"
)

// bindLaunches attaches a native session to a launch that has no key yet and
// fills the derived turn activity. A session started from a directory has no
// identity until the Agent writes its first transcript, so this is the
// zero-hook fallback for that window: the terminal keeps running, and the
// structured view attaches as soon as the file exists.
func (s *Server) bindLaunches(r *http.Request, launches []terminal.Launch) []terminal.Launch {
	if s.Terminal == nil || len(launches) == 0 {
		return launches
	}
	needList := false
	for _, launch := range launches {
		if launch.Key == "" {
			needList = true
			break
		}
	}
	var items []sessions.Session
	if needList {
		if list, _, err := s.directory().List(); err == nil {
			items = list
		}
	}
	for i := range launches {
		launch := &launches[i]
		if launch.Key == "" {
			if match, ok := matchLaunchSession(items, *launch); ok {
				launch.Key = match.Key
				launch.NativeSessionID = match.ID
				launch.TranscriptPath = match.File
			}
		}
		if launch.NativeSessionID == "" && launch.Key != "" {
			if session, found, err := s.directory().Get(launch.Key); err == nil && found {
				launch.NativeSessionID = session.ID
				launch.TranscriptPath = session.File
			}
		}
		if s.Activity == nil {
			continue
		}
		session, found, err := s.directory().Get(launch.Key)
		if err != nil || !found || session.Key == "" {
			continue
		}
		if state, err := s.Activity.TurnState(session); err == nil {
			launch.Activity = string(state)
			launch.ActivityUpdatedAt = time.Now().UTC()
		}
	}
	return launches
}

// matchLaunchesForScope drops launches a restricted caller may not see. It runs
// after binding so a launch that just attached to a session outside the grant
// is hidden exactly like any other session in that repository.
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

// matchLaunchSession finds the newest transcript this launch could have
// produced: same Agent, same working directory, written after the launch
// started. The directory match is deliberately conservative; a launch that
// matches nothing simply stays terminal-only.
func matchLaunchSession(items []sessions.Session, launch terminal.Launch) (sessions.Session, bool) {
	if launch.Agent == "" || launch.CWD == "" {
		return sessions.Session{}, false
	}
	// Transcript timestamps and the launch clock come from the same machine but
	// can differ by a few seconds around a slow start.
	earliest := launch.Created.Add(-5 * time.Second)
	var best sessions.Session
	for _, item := range items {
		if item.Agent != launch.Agent || !sameNativePath(item.CWD, launch.CWD) {
			continue
		}
		if !item.Updated.IsZero() && item.Updated.Before(earliest) {
			continue
		}
		if item.Key == "" || item.Hidden {
			continue
		}
		if best.Key == "" || item.Updated.After(best.Updated) {
			best = item
		}
	}
	return best, best.Key != ""
}

// samePath compares two native working directories the way the host would.
func sameNativePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	cleanedA, cleanedB := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(cleanedA, cleanedB)
	}
	return cleanedA == cleanedB
}
