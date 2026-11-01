package hub

import "agentrepo/internal/model"

// FullAccess reports whether the grant is the whole directory.
func FullAccess(repos []string) bool {
	for _, repo := range repos {
		if repo == "*" {
			return true
		}
	}
	return false
}

// CanAccessRepo matches stable keys, short names and legacy project values.
// Callers resolve aliases against visible sessions before accepting a query.
func CanAccessRepo(repos []string, identities ...string) bool {
	if FullAccess(repos) {
		return true
	}
	for _, repo := range repos {
		for _, identity := range identities {
			if identity != "" && repo == identity {
				return true
			}
		}
	}
	return false
}

// FilterSessions keeps the sessions a grant may list. A full grant returns
// the input unchanged.
func FilterSessions(items []model.Session, repos []string) []model.Session {
	if FullAccess(repos) {
		if items == nil {
			return []model.Session{}
		}
		return items
	}
	out := make([]model.Session, 0)
	for _, item := range items {
		if CanAccessRepo(repos, item.RepoKey, item.RepoName, item.Project) {
			out = append(out, item)
		}
	}
	return out
}

// Decide is the repository boundary for one session. A caller who is not fully
// granted receives ErrForbidden both when the session is outside the grant and
// when it does not exist, so the two outcomes stay indistinguishable.
func Decide(repos []string, item model.Session, ok bool, err error) (model.Session, bool, error) {
	if err != nil {
		return model.Session{}, false, err
	}
	if FullAccess(repos) {
		return item, ok, nil
	}
	if !ok || !CanAccessRepo(repos, item.RepoKey, item.RepoName, item.Project) {
		return model.Session{}, false, ErrForbidden
	}
	return item, true, nil
}
