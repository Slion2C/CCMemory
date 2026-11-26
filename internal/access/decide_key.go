package access

import (
	"context"
	"strings"

	"agentrepo/internal/auth"
	kernel "agentrepo/internal/kernel"
)

// RepoGrantFacts is the reduced evidence needed to resolve one repository grant.
// It is shared with the storage capability that answers it from exact lookups.
type RepoGrantFacts = kernel.RepoGrantFacts

// RepoGrantIndex resolves the reduced facts for one repository grant. An
// implementation must answer from exact lookups over the complete active
// directory and must never materialize the directory snapshot.
type RepoGrantIndex interface {
	RepoGrantFacts(ctx context.Context, grant string) (RepoGrantFacts, error)
}

// DecideKey is Decide for one exactly resolved session. The caller supplies the
// single session row together with its presence; the index supplies legacy
// alias facts only for grants that are not stable identities. The answer is the
// same repository boundary the snapshot path applies: full-grant bypass, exact
// stable identity, then unique legacy display name or project path.
func DecideKey(ctx context.Context, repos []string, item Session, ok bool, index RepoGrantIndex) (Session, bool, error) {
	if auth.FullAccess(repos) {
		return item, ok, nil
	}
	if !ok {
		return Session{}, false, auth.ErrForbidden
	}
	for _, grant := range repos {
		allowed, err := grantAllowsItem(ctx, grant, item, index)
		if err != nil {
			return Session{}, false, err
		}
		if allowed {
			return item, true, nil
		}
	}
	return Session{}, false, auth.ErrForbidden
}

// grantAllowsItem applies one repository grant to one exact session row. Stable
// "local:"/"git:" identities are never aliases, so they need no directory-wide
// evidence; every other grant is resolved through the exact alias facts.
func grantAllowsItem(ctx context.Context, grant string, item Session, index RepoGrantIndex) (bool, error) {
	if strings.HasPrefix(grant, "local:") || strings.HasPrefix(grant, "git:") {
		return item.RepoKey == grant, nil
	}
	if index == nil {
		return false, nil
	}
	facts, err := index.RepoGrantFacts(ctx, grant)
	if err != nil {
		return false, err
	}
	return grantFactsMatch(grant, facts, item), nil
}

// grantFactsMatch mirrors resolveRepoGrant over the reduced facts. A stable
// identity of the same text has priority over every alias; a display name or
// project path that identifies more than one repository authorizes nothing,
// exactly as the snapshot matcher does.
func grantFactsMatch(grant string, facts RepoGrantFacts, item Session) bool {
	if facts.ExactKey {
		return item.RepoKey == grant
	}
	switch {
	case len(facts.NameIdentities) == 1:
		return item.RepoName == grant && repoItemIdentity(item) == facts.NameIdentities[0]
	case len(facts.NameIdentities) > 1:
		return false
	case len(facts.ProjectIdentities) == 1:
		return item.Project == grant && projectIdentity(item) == facts.ProjectIdentities[0]
	}
	return false
}
