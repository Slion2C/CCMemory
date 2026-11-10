package sessions

import "sort"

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
