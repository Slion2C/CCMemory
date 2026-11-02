package hub

import (
	"strings"

	"agentrepo/internal/model"
)

// FullAccess reports whether the grant is the whole directory.
func FullAccess(repos []string) bool {
	for _, repo := range repos {
		if repo == "*" {
			return true
		}
	}
	return false
}

// CanAccessRepo matches exact identities. Legacy aliases must be resolved with
// FilterByRepo against the complete session collection before this helper is
// used for an authorization decision.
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

// repoGrantMatcher is the result of resolving one grant against one complete
// directory snapshot. Resolving the grant once keeps restricted filtering
// linear in the number of sessions instead of repeatedly scanning the whole
// snapshot for every session.
type repoGrantMatcher struct {
	grant     string
	exactKey  string
	nameKey   string
	projectID string
}

func repoItemIdentity(item model.Session) string {
	if item.RepoKey != "" {
		return item.RepoKey
	}
	return item.DeviceID + "\x00" + item.Project
}

func projectIdentity(item model.Session) string {
	return item.DeviceID + "\x00" + item.RepoKey
}

func resolveRepoGrant(items []model.Session, grant string) repoGrantMatcher {
	matcher := repoGrantMatcher{grant: grant}
	// local:/git: values are stable repository identities. They are never
	// aliases, so a stale or temporarily absent snapshot entry must not make
	// the grant fall back to a same-named project or path.
	if strings.HasPrefix(grant, "local:") || strings.HasPrefix(grant, "git:") {
		for _, item := range items {
			if item.RepoKey == grant {
				matcher.exactKey = grant
				break
			}
		}
		return matcher
	}
	// A stable key has priority over every legacy alias, even if a repository
	// happens to have the same display name or project path.
	for _, item := range items {
		if item.RepoKey == grant {
			matcher.exactKey = grant
			return matcher
		}
	}

	nameKeys := map[string]struct{}{}
	for _, item := range items {
		if item.RepoName == grant {
			nameKeys[repoItemIdentity(item)] = struct{}{}
		}
	}
	if len(nameKeys) == 1 {
		for key := range nameKeys {
			matcher.nameKey = key
		}
		return matcher
	}
	// A name with multiple identities is ambiguous and deliberately produces
	// no matcher. Only a unique project identity may use the legacy path form.
	if len(nameKeys) > 1 {
		return matcher
	}

	projectIDs := map[string]struct{}{}
	for _, item := range items {
		if item.Project == grant {
			projectIDs[projectIdentity(item)] = struct{}{}
		}
	}
	if len(projectIDs) == 1 {
		for id := range projectIDs {
			matcher.projectID = id
		}
	}
	return matcher
}

func (m repoGrantMatcher) matches(item model.Session) bool {
	switch {
	case m.exactKey != "":
		return item.RepoKey == m.exactKey
	case m.nameKey != "":
		return item.RepoName == m.grant && repoItemIdentity(item) == m.nameKey
	case m.projectID != "":
		return item.Project == m.grant && projectIdentity(item) == m.projectID
	default:
		return false
	}
}

// FilterByRepo resolves legacy aliases against the complete visible set. A
// stable repoKey is always exact; a short name must identify one repoKey and a
// project path must identify one device-scoped identity. This prevents a
// restricted grant such as "demo" or "/work/demo" from opening collisions.
func FilterByRepo(items []model.Session, grant string) []model.Session {
	if FullAccess([]string{grant}) {
		return append([]model.Session(nil), items...)
	}
	matcher := resolveRepoGrant(items, grant)
	out := make([]model.Session, 0)
	for _, item := range items {
		if matcher.matches(item) {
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
	matchers := make([]repoGrantMatcher, 0, len(repos))
	for _, repo := range repos {
		matchers = append(matchers, resolveRepoGrant(items, repo))
	}
	out := make([]model.Session, 0)
	for _, item := range items {
		for _, matcher := range matchers {
			if matcher.matches(item) {
				out = append(out, item)
				break
			}
		}
	}
	return out
}

func sameSession(a, b model.Session) bool {
	return a.Key == b.Key && a.DeviceID == b.DeviceID
}

func authorizedSession(items []model.Session, repos []string, item model.Session) bool {
	for _, candidate := range FilterSessions(items, repos) {
		if sameSession(candidate, item) {
			return true
		}
	}
	return false
}

// Decide is the repository boundary for one session. A caller who is not fully
// granted receives ErrForbidden both when the session is outside the grant and
// when it does not exist, so the two outcomes stay indistinguishable. The
// optional visible collection is required when a restricted caller uses a
// legacy short name or project path; production callers always provide it.
func Decide(repos []string, item model.Session, ok bool, err error, visible ...[]model.Session) (model.Session, bool, error) {
	if err != nil {
		return model.Session{}, false, err
	}
	if FullAccess(repos) {
		return item, ok, nil
	}
	if !ok {
		return model.Session{}, false, ErrForbidden
	}
	if len(visible) > 0 {
		if !authorizedSession(visible[0], repos, item) {
			return model.Session{}, false, ErrForbidden
		}
	} else if !CanAccessRepo(repos, item.RepoKey) {
		// A single session cannot prove that a legacy alias is unique. Stable
		// repo keys are safe to match without the collection; aliases are not.
		return model.Session{}, false, ErrForbidden
	}
	return item, true, nil
}
