package sessions

import (
	"strings"

	"agentrepo/internal/auth"
)

// BlobAccess is the repository/project/session authorization decision for CAS
// operations. Content passes the caller scope here instead of reimplementing
// the identity rules.
type BlobAccess struct {
	Repos    []string
	DeviceID string
	Admin    bool
	Local    bool
	Sessions []Session
	// SessionsProvided distinguishes an absent snapshot from a complete empty one.
	SessionsProvided bool
	// SnapshotProvidedByDevice records which owner devices have submitted a
	// complete snapshot in their current pairing generation.
	SnapshotProvidedByDevice map[string]bool
}

func (c BlobAccess) SnapshotProvided() bool {
	return c.SessionsProvided || c.Sessions != nil
}

func (c BlobAccess) SnapshotProvidedFor(deviceID string) bool {
	if c.SnapshotProvidedByDevice != nil {
		return c.SnapshotProvidedByDevice[deviceID]
	}
	return c.SnapshotProvided()
}

func (c BlobAccess) CanProject(project string) bool {
	if c.Admin || c.Local || auth.FullAccess(c.Repos) {
		return true
	}
	if !c.SnapshotProvided() {
		for _, grant := range c.Repos {
			if !strings.HasPrefix(grant, "local:") && !strings.HasPrefix(grant, "git:") && grant == project {
				return true
			}
		}
		return false
	}
	for _, item := range FilterSessions(c.Sessions, c.Repos) {
		if item.Project == project && item.RepoKey != "" {
			return true
		}
	}
	return false
}

func (c BlobAccess) CanBlobSpec(project, sessionKey string) bool {
	if c.Admin || c.Local || auth.FullAccess(c.Repos) {
		return true
	}
	if !c.SnapshotProvided() {
		return c.CanProject(project)
	}
	_, ok := c.BlobRepoKey(project, sessionKey, c.DeviceID)
	return ok
}

func (c BlobAccess) CanBlobRef(project, sessionKey, ownerDeviceID, repoKey string) bool {
	if c.Admin || c.Local {
		return true
	}
	if c.DeviceID != "" && ownerDeviceID != c.DeviceID {
		return false
	}
	if auth.FullAccess(c.Repos) {
		return true
	}
	if !c.SnapshotProvidedFor(ownerDeviceID) {
		return c.DeviceID != "" && ownerDeviceID == c.DeviceID && c.CanProject(project)
	}
	if repoKey == "" || ownerDeviceID == "" {
		return false
	}
	for _, item := range FilterSessions(c.Sessions, c.Repos) {
		if item.RepoKey != repoKey || item.Project != project {
			continue
		}
		if item.DeviceID != ownerDeviceID {
			continue
		}
		if sessionKey != "" && !blobRefSessionMatches(item, sessionKey) {
			continue
		}
		return true
	}
	return false
}

func (c BlobAccess) BlobRepoKey(project, sessionKey, ownerDeviceID string) (string, bool) {
	if !c.SnapshotProvided() {
		return "", true
	}
	keys := map[string]struct{}{}
	for _, item := range FilterSessions(c.Sessions, c.Repos) {
		if item.RepoKey == "" || item.Project != project {
			continue
		}
		if ownerDeviceID != "" && item.DeviceID != ownerDeviceID {
			continue
		}
		if sessionKey != "" && !blobRefSessionMatches(item, sessionKey) {
			continue
		}
		keys[item.RepoKey] = struct{}{}
	}
	if len(keys) != 1 {
		if c.Admin || c.Local || auth.FullAccess(c.Repos) {
			return "", true
		}
		return "", false
	}
	for key := range keys {
		return key, true
	}
	return "", false
}

func blobRefSessionMatches(item Session, key string) bool {
	if item.Key == key {
		return true
	}
	// Hub directory keys namespace remote sessions while blob declarations keep
	// the runner's native session key. Accept that one representation pair only.
	prefix := "device:" + item.DeviceID + ":"
	return strings.HasPrefix(item.Key, prefix) && strings.TrimPrefix(item.Key, prefix) == key
}
