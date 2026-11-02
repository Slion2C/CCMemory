package sessions

import (
	auth "agentrepo/internal/auth"
)

// FilterSessions keeps the sessions a grant may list. A full grant returns
// the input unchanged.
func FilterSessions(items []Session, repos []string) []Session {
	if auth.FullAccess(repos) {
		if items == nil {
			return []Session{}
		}
		return items
	}
	out := make([]Session, 0)
	for _, item := range items {
		if auth.CanAccessRepo(repos, item.Project) {
			out = append(out, item)
		}
	}
	return out
}

// Decide is the repository boundary for one session. A caller who is not fully
// granted receives ErrForbidden both when the session is outside the grant and
// when it does not exist, so the two outcomes stay indistinguishable.
func Decide(repos []string, item Session, ok bool, err error) (Session, bool, error) {
	if err != nil {
		return Session{}, false, err
	}
	if auth.FullAccess(repos) {
		return item, ok, nil
	}
	if !ok || !auth.CanAccessRepo(repos, item.Project) {
		return Session{}, false, auth.ErrForbidden
	}
	return item, true, nil
}
