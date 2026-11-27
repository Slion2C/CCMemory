package app

import (
	"context"

	"agentrepo/internal/access"
	"agentrepo/internal/sessions"
	"agentrepo/internal/transport/httpapi"
)

// sessionDirectory is the exact single-key read the authorizer needs. The
// catalog service implements it through the source's precise session lookup, so
// answering one key never materializes the directory snapshot.
type sessionDirectory interface {
	Get(key string) (sessions.Session, bool, error)
}

// sessionKeyAuthorizer implements httpapi.SessionKeyAuthorizer. It resolves one
// directory key exactly, then applies access.DecideKey so the hot path keeps the
// same repository boundary as the snapshot path (full-grant bypass, stable
// repo-key match, unique legacy name/path alias) without calling List.
type sessionKeyAuthorizer struct {
	directory sessionDirectory
	grants    access.RepoGrantIndex
}

var _ httpapi.SessionKeyAuthorizer = (*sessionKeyAuthorizer)(nil)

func newSessionKeyAuthorizer(directory sessionDirectory, grants access.RepoGrantIndex) *sessionKeyAuthorizer {
	return &sessionKeyAuthorizer{directory: directory, grants: grants}
}

// AuthorizeSessionKey answers one session key. A restricted caller receives
// auth.ErrForbidden for an absent key, matching the snapshot authorizer, so the
// two outcomes stay indistinguishable at the transport boundary.
func (a *sessionKeyAuthorizer) AuthorizeSessionKey(ctx context.Context, repos []string, key string) (sessions.Session, bool, error) {
	item, ok, err := a.directory.Get(key)
	if err != nil {
		return sessions.Session{}, false, err
	}
	return access.DecideKey(ctx, repos, item, ok, a.grants)
}

// hubSessionKeyAuthorizer installs the exact-key authorizer for Hub mode only.
// Local mode has no remote browser principals and keeps the historical nil
// fallback; offline maintenance paths that carry no resources also keep it.
func hubSessionKeyAuthorizer(cfg Config, svc *resources) httpapi.SessionKeyAuthorizer {
	if cfg.Kind != Hub || svc == nil || svc.Service == nil || svc.db == nil {
		return nil
	}
	return newSessionKeyAuthorizer(svc.Service, svc.db)
}
