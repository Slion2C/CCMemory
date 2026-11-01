package hub

import (
	"context"
	"errors"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/gitmeta"
	"agentrepo/internal/repository/hubdb"
)

// ApplyWorkspaces atomically replaces the authenticated device's snapshot.
// Sharing the revoke/attach lock prevents in-flight snapshots restoring rows
// after a revoke. Identity, ownership and session metadata are server-derived.
func (d *Devices) ApplyWorkspaces(ctx context.Context, id string, frame model.RunnerFrame) error {
	return d.applyWorkspaces(ctx, id, 0, frame)
}

// ApplyWorkspacesForGeneration rejects frames decoded by a socket that was
// replaced by a newer pairing.
func (d *Devices) ApplyWorkspacesForGeneration(ctx context.Context, id string, generation uint64, frame model.RunnerFrame) error {
	return d.applyWorkspaces(ctx, id, generation, frame)
}

func (d *Devices) applyWorkspaces(ctx context.Context, id string, generation uint64, frame model.RunnerFrame) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return ErrDeviceToken
	}
	if generation != 0 && generation != d.generation[id] {
		return ErrDeviceToken
	}
	repos, err := d.store.DeviceRepos(ctx, id)
	if err != nil {
		return ErrDeviceToken
	}
	byPath := map[string]model.RepoWorkspace{}
	for _, raw := range frame.Workspaces {
		if _, ok := byPath[raw.CWD]; ok {
			return errors.New("工作区路径重复")
		}
		w := gitmeta.ScopeWorkspace(id, raw)
		w.UpdatedAt = time.Now().UTC()
		byPath[w.CWD] = w
	}
	items := []model.Session{}
	used := map[string]bool{}
	keys := map[string]bool{}
	for _, item := range frame.Sessions {
		w, ok := byPath[item.CWD]
		if !ok || !hubdb.NativeKey(item.Key) || keys[item.Key] {
			return errors.New("会话快照无效")
		}
		keys[item.Key] = true
		item.DeviceID = id
		item.DeviceName = ""
		item.RepoKey = w.RepoKey
		item.RepoName = w.RepoName
		item.LocalOnly = w.LocalOnly
		// Project is a legacy presentation field. A runner can forge it, so
		// derive it from the already-bound CWD exactly as the native catalog
		// does before applying repository grants or persisting the snapshot.
		item.Project = gitmeta.ProjectFromCWD(item.CWD)
		item.File = ""
		item.Home = ""
		item.Favorite = false
		item.Hidden = false
		items = append(items, item)
	}
	items = FilterSessions(items, repos)
	for _, item := range items {
		used[item.CWD] = true
	}
	workspaces := []model.RepoWorkspace{}
	for cwd, w := range byPath {
		if used[cwd] {
			workspaces = append(workspaces, w)
		}
	}
	return d.store.ReplaceDirectory(ctx, id, items, nil, workspaces)
}

func (d *Devices) SubscribeRefresh() (chan struct{}, func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ch := make(chan struct{}, 1)
	if d.refresh == nil {
		d.refresh = map[chan struct{}]bool{}
	}
	d.refresh[ch] = true
	return ch, func() { d.mu.Lock(); delete(d.refresh, ch); d.mu.Unlock() }
}

func (d *Devices) BroadcastRefresh() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for ch := range d.refresh {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
