package catalog

import (
	"context"
	"sort"

	"agentrepo/internal/sessions"
)

func (s *Service) IsLocalSession(item Session) bool {
	return item.DeviceID == "" || item.DeviceID == s.deviceID
}

// RepositoriesFor filters each device mapping before aggregation. A legacy
// path grant must not expose another device's paths just because repoKey agrees.
func (s *Service) RepositoriesFor(items []Session) ([]RepositorySummary, error) {
	workspaces, err := s.store.Workspaces(context.Background())
	if err != nil {
		return nil, err
	}
	visible := map[string]bool{}
	for _, item := range items {
		visible[item.DeviceID+"\x00"+item.CWD] = true
	}
	filtered := []RepoWorkspace{}
	seen := map[string]bool{}
	for _, w := range workspaces {
		if !visible[w.DeviceID+"\x00"+w.CWD] {
			continue
		}
		if s.repositories.Online != nil {
			w.Online = s.repositories.Online(w.DeviceID)
		} else {
			w.Online = w.DeviceID == s.deviceID
		}
		filtered = append(filtered, w)
		seen[w.DeviceID+"\x00"+w.CWD] = true
	}
	// v2 databases have sessions but no device_workspaces rows, and their
	// repo_key columns are empty. Store reads derive a device-scoped local key;
	// provide the equivalent workspace summary so /api/repos and the UI still
	// show the repository as "仅限本机" under the same authorization filter.
	for _, item := range items {
		identity := item.DeviceID + "\x00" + item.CWD
		if item.RepoKey == "" || seen[identity] {
			continue
		}
		online := item.DeviceID == s.deviceID
		if s.repositories.Online != nil {
			online = s.repositories.Online(item.DeviceID)
		}
		filtered = append(filtered, RepoWorkspace{
			DeviceID:     item.DeviceID,
			DeviceName:   item.DeviceName,
			Online:       online,
			CWD:          item.CWD,
			Project:      item.Project,
			RepoKey:      item.RepoKey,
			RepoName:     item.RepoName,
			LocalOnly:    item.LocalOnly,
			WorktreeRoot: item.CWD,
			StatusKnown:  false,
			IsGit:        false,
			UpdatedAt:    item.Updated,
		})
		seen[identity] = true
	}
	return sessions.AggregateRepositories(items, filtered), nil
}

func AggregateRepositories(items []Session, workspaces []RepoWorkspace) []RepositorySummary {
	byKey := map[string]*RepositorySummary{}
	for _, item := range items {
		key := item.RepoKey
		if key == "" {
			continue
		}
		if byKey[key] == nil {
			byKey[key] = &RepositorySummary{RepoKey: key, Name: item.RepoName, LocalOnly: item.LocalOnly, Workspaces: []RepoWorkspace{}}
		}
		byKey[key].SessionCount++
	}
	for _, w := range workspaces {
		if repo := byKey[w.RepoKey]; repo != nil {
			repo.Workspaces = append(repo.Workspaces, w)
		}
	}
	out := make([]RepositorySummary, 0, len(byKey))
	for _, repo := range byKey {
		out = append(out, *repo)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RepoKey < out[j].RepoKey })
	return out
}
