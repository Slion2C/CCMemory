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

// FilterByRepo resolves legacy aliases against the complete visible set. A
// stable repoKey is always exact; a short name must identify one repoKey and a
// project path must identify one device-scoped identity. This prevents a
// restricted grant such as "demo" or "/work/demo" from opening collisions.
func FilterByRepo(items []model.Session, grant string) []model.Session {
	if FullAccess([]string{grant}) {
		return append([]model.Session(nil), items...)
	}
	keys := map[string]bool{}
	projectIDs := map[string]bool{}
	for _, item := range items {
		if item.RepoKey == grant {
			keys[item.RepoKey] = true
		}
	}
	if len(keys) == 0 {
		for _, item := range items {
			if item.RepoName == grant {
				key := item.RepoKey
				if key == "" {
					key = item.DeviceID + "\x00" + item.Project
				}
				keys[key] = true
			}
		}
	}
	if len(keys) == 0 {
		for _, item := range items {
			if item.Project == grant {
				projectIDs[item.DeviceID+"\x00"+item.RepoKey] = true
			}
		}
	}
	out := make([]model.Session, 0)
	for _, item := range items {
		key := item.RepoKey
		if key == "" {
			key = item.DeviceID + "\x00" + item.Project
		}
		if item.RepoKey == grant || (len(keys) == 1 && keys[key] && item.RepoName == grant) ||
			(len(projectIDs) == 1 && projectIDs[item.DeviceID+"\x00"+item.RepoKey] && item.Project == grant) {
			out = append(out, item)
		}
	}
	return out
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
	visible := append([]model.Session(nil), items...)
	for _, item := range items {
		matchedItem := false
		for _, repo := range repos {
			matched := FilterByRepo(visible, repo)
			for _, candidate := range matched {
				if candidate.Key == item.Key && candidate.DeviceID == item.DeviceID {
					out = append(out, item)
					matchedItem = true
					break
				}
			}
			if matchedItem {
				break
			}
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
