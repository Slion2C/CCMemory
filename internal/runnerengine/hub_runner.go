package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/transport/hubclient"
)

// buildListening converts discovered native sessions into Hub candidate rows.
// The managed-run Prepare path and a plain directory scan share it, so a new
// native session appears in the import picker even when no run is pending.
func buildListening(deviceID string, items []sessions.Session, copies []lineage.Copy) ([]lineage.Listening, map[string]sessions.Session) {
	in := []lineage.Listening{}
	byID := map[string]sessions.Session{}
	for _, item := range items {
		id, err := runner.CandidateID(deviceID, item)
		if err != nil {
			continue
		}
		byID[id] = item
		listening := lineage.Listening{ID: id, NativeKey: item.Key, RepoKey: item.RepoKey, Title: redact.Text(item.Title), Agent: item.Agent, CWD: item.CWD, UpdatedAt: item.Updated}
		for _, c := range copies {
			if c.DeviceID != deviceID {
				continue
			}
			if c.ID == id || (c.HomeID != "" && runner.PhysicalCopyID(deviceID, c.HomeID, c.FileInstanceID, c.NativeKey) == id) {
				if c.LineageID != "" {
					listening.CopyID = c.ID
				}
			}
		}
		in = append(in, listening)
	}
	return in, byID
}

type listeningSource interface {
	Snapshot(ctx context.Context, device string) ([]sessions.Session, []sessions.RepoWorkspace, error)
}

type listeningTransport interface {
	ProtocolSnapshot(ctx context.Context, token string) (lineage.Snapshot, error)
	ListeningInventory(ctx context.Context, token string, in []lineage.Listening, rt lineage.Runtime) (lineage.Inventory, error)
}

// ReportListeningInventory refreshes the Hub candidate table after a directory
// scan. Without this, a newly created native session stays in the device
// directory but never appears in the import picker until a managed run happens
// to prepare it.
func ReportListeningInventory(ctx context.Context, source listeningSource, transport listeningTransport, token string, rt lineage.Runtime) error {
	snap, err := transport.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	// The snapshot runtime is the Hub's current protocol authority. Use it for
	// the replace guard instead of a possibly stale local runtime.
	deviceID := snap.Runtime.DeviceID
	if deviceID == "" {
		deviceID = rt.DeviceID
	}
	if deviceID == "" {
		return errors.New("Hub 快照没有设备运行权，无法刷新候选")
	}
	items, _, err := source.Snapshot(ctx, deviceID)
	if err != nil {
		return err
	}
	in, _ := buildListening(deviceID, items, snap.Copies)
	_, err = transport.ListeningInventory(ctx, token, in, snap.Runtime)
	return err
}

func ConfigureHubRunner(cfg Options, p *runner.ProtocolRunner, source *Source, transport *hubclient.ControlClient, x *runner.Executor, schedule func(func(context.Context))) {
	p.OnActivated = x.ResetStream
	p.ObservationBudget = 100 * time.Millisecond
	var reportedRevision uint64
	var savedSelection string
	auditAfter := map[string]time.Time{}
	var workspaceReportAfter time.Time
	p.DiscoverNew = func(ctx context.Context, r runner.ProtocolReceipt) (sessions.Session, bool, error) {
		cat := sessionfs.New([]sessions.Root{{Agent: r.Agent, Home: r.Copy.HomeID}}, cfg.Agents.Transcripts()...)
		cat.DerivedDir = sessionfs.DerivedBase(cfg.DataDir)
		items, _ := cat.Refresh()
		preassigned := ""
		discoveryReady := false
		var knownIDs []string
		if process, ok := r.CaptureProcess.(*Process); ok {
			preassigned = process.SessionID()
			discoveryReady, knownIDs = process.KnownSessionIDs()
		}
		item, found, err := discoverNewSessionWithSnapshot(items, preassigned, discoveryReady, knownIDs)
		if err != nil || !found {
			return sessions.Session{}, found, err
		}
		source.Remember(item)
		return item, true, nil
	}
	p.PrepareStep = func(ctx context.Context, token string, p *runner.ProtocolRunner, snap lineage.Snapshot) error {
		rt := p.Runtime()
		items, spaces, err := source.Snapshot(ctx, rt.DeviceID)
		if err != nil {
			return err
		}
		if time.Now().After(workspaceReportAfter) {
			if err = ReportProjectWorkspaces(ctx, transport, token, rt, cfg.DataDir); err != nil {
				return err
			}
			workspaceReportAfter = time.Now().Add(15 * time.Second)
		}
		schedule(func(job context.Context) {
			_ = maintainCheckpointWorkspaces(job, cfg.DataDir, transport, token, rt, snap.States, spaces, auditAfter)
		})
		in, byID := buildListening(rt.DeviceID, items, snap.Copies)
		var inventory lineage.Inventory
		revision := source.ScanRevision()
		if revision != reportedRevision {
			inventory, err = transport.ListeningInventory(ctx, token, in, rt)
			if err == nil {
				reportedRevision = revision
			}
		} else {
			inventory, err = transport.ListeningSelection(ctx, token, rt.DeviceID)
		}
		if err != nil {
			return err
		}
		selected := map[string]string{}
		if cfg.AutoListen {
			for _, c := range inventory.Candidates {
				if c.Selected && c.LineageID != "" {
					selected[c.ID] = c.LineageID
					if c.CopyID != "" {
						selected[c.CopyID] = c.LineageID
					}
				}
			}
		} else {
			// Even with AutoListen disabled, an actively running managed session
			// on this runtime must stay in Selection so Step renews its managed
			// lease and uploads live history while running. Once stopped, its
			// lease drops to "observed" and ReleaseUnselected releases it as soon
			// as any final checkpoint finishes.
			for _, st := range snap.States {
				if st.Lease != nil && st.Lease.Mode == "managed" && st.Lease.Runtime == rt {
					selected[st.Lease.CopyID] = st.ID
					for _, cp := range snap.Copies {
						if cp.ID == st.Lease.CopyID && cp.HomeID != "" {
							selected[runner.PhysicalCopyID(cp.DeviceID, cp.HomeID, cp.FileInstanceID, cp.NativeKey)] = st.ID
						}
					}
				}
			}
		}
		// A legacy transfer target is an explicit Hub operation. Its original
		// and restored copies must stay observable even though discovery did
		// not select them, or the restored copy is never registered.
		for id, item := range byID {
			for _, st := range snap.States {
				for _, run := range st.Runs {
					if run.Runtime != rt || run.State != "pending" || run.Origin == "hub" {
						continue
					}
					for _, cp := range snap.Copies {
						if cp.ID == run.CopyID && cp.NativeKey == item.Key {
							selected[id] = st.ID
						}
					}
				}
			}
		}
		p.ObservationPaused = map[string]bool{}
		executions, err := transport.Executions(ctx, token)
		if err != nil {
			return err
		}
		for _, e := range executions {
			if operation := e.Transfer; operation != nil && operation.Phase != "complete" && operation.Phase != "failed" {
				p.ObservationPaused[e.Key] = true
			}
		}
		p.Selection = selected
		raw, err := json.Marshal(selected)
		if err != nil {
			return err
		}
		if string(raw) != savedSelection {
			if err = atomicfile.Write(filepath.Join(cfg.DataDir, "runner", "listening.json"), raw); err != nil {
				return err
			}
			savedSelection = string(raw)
		}
		if err = p.ReleaseUnselected(ctx, snap); err != nil {
			return err
		}
		copiesByID := map[string]lineage.Copy{}
		for _, cp := range snap.Copies {
			copiesByID[cp.ID] = cp
		}
		resolveLocal := func(st lineage.State, candidateID string) (sessions.Session, lineage.Copy, bool) {
			if bound := st.DeviceCopies[rt.DeviceID]; bound != "" {
				if cp, ok := copiesByID[bound]; ok {
					id := cp.ID
					if cp.HomeID != "" {
						id = runner.PhysicalCopyID(cp.DeviceID, cp.HomeID, cp.FileInstanceID, cp.NativeKey)
					}
					if item, ok := byID[id]; ok {
						return item, cp, true
					}
				}
			}
			for _, cp := range snap.Copies {
				if cp.LineageID != st.ID || cp.DeviceID != rt.DeviceID {
					continue
				}
				id := cp.ID
				if cp.HomeID != "" {
					id = runner.PhysicalCopyID(cp.DeviceID, cp.HomeID, cp.FileInstanceID, cp.NativeKey)
				}
				if item, ok := byID[id]; ok {
					return item, cp, true
				}
			}
			if candidateID != "" {
				if item, ok := byID[candidateID]; ok {
					return item, lineage.Copy{ID: candidateID, DeviceID: rt.DeviceID, NativeKey: item.Key, LineageID: st.ID}, true
				}
			}
			for _, c := range inventory.Candidates {
				if c.LineageID == st.ID && c.DeviceID == rt.DeviceID {
					if item, ok := byID[c.ID]; ok {
						return item, lineage.Copy{ID: c.ID, DeviceID: rt.DeviceID, NativeKey: item.Key, LineageID: st.ID}, true
					}
				}
			}
			return sessions.Session{}, lineage.Copy{}, false
		}
		for _, st := range snap.States {
			if req := st.SyncRequest; req != nil && req.Stage != "FAILED" && (req.DeviceID == "" || req.DeviceID == rt.DeviceID) {
				item, cp, found := resolveLocal(st, req.CandidateID)
				if !found {
					if err := p.SyncProgress(ctx, st.ID, req.ID, "FAILED", "本地未找到对应的原生会话文件"); err != nil {
						return err
					}
				} else {
					localCopies := map[string]lineage.Copy{cp.ID: cp}
					for id, existing := range copiesByID {
						if existing.LineageID == st.ID {
							localCopies[id] = existing
						}
					}
					cur := st
					if err := p.SyncCopy(ctx, item, &cur, localCopies, false); err != nil {
						if errors.Is(err, context.Canceled) || errors.Is(err, runner.ErrUnauthorized) {
							return err
						}
						if pErr := p.SyncProgress(ctx, st.ID, req.ID, "FAILED", err.Error()); pErr != nil {
							return pErr
						}
					} else {
						if err := p.SyncComplete(ctx, st.ID, req.ID); err != nil {
							return err
						}
						cur.SyncRequest = nil
						if !cfg.AutoListen && cur.Lease != nil && cur.Lease.Mode == "observed" && cur.Lease.Runtime == rt && cur.CheckpointRequest == nil {
							if err := p.ReleaseObserver(ctx, cur); err != nil {
								return err
							}
						}
					}
				}
			}
			if req := st.CheckpointRequest; req != nil && req.Stage != "FAILED" && st.Lease == nil && (req.DeviceID == "" || req.DeviceID == rt.DeviceID) {
				if item, cp, found := resolveLocal(st, ""); found {
					localCopies := map[string]lineage.Copy{cp.ID: cp}
					for id, existing := range copiesByID {
						if existing.LineageID == st.ID {
							localCopies[id] = existing
						}
					}
					cur := st
					if err := p.SyncCopy(ctx, item, &cur, localCopies, true); err != nil {
						if errors.Is(err, context.Canceled) || errors.Is(err, runner.ErrUnauthorized) {
							return err
						}
					}
				}
			}
		}
		for _, st := range snap.States {
			for _, run := range st.Runs {
				if run.Runtime.DeviceID == rt.DeviceID && run.AbortIntegration == "pending" {
					if err := ReportIntegrationAbort(ctx, cfg.DataDir, transport, token, rt, st.ID, run); err != nil {
						return err
					}
					continue
				}
				if run.Runtime != rt || run.State != "pending" || run.Origin != "hub" {
					continue
				}
				if _, done := p.Receipt(run.ID); done {
					continue
				}
				// The selected runtime waits for the previous observer to
				// release responsibility. Its pending Run remains retryable.
				if l := st.Lease; l != nil && l.Mode == "observed" && l.Runtime != rt {
					continue
				}

				if err = PrepareHubStart(ctx, cfg, source, p, transport, token, st, run, snap, byID); err != nil {
					if errors.Is(err, runner.ErrObservationPending) {
						continue
					}
					if errors.Is(err, context.Canceled) || errors.Is(err, runner.ErrUnauthorized) {
						return err
					}
					if err = p.Fail(ctx, st.ID, run, err); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
}

func PrepareHubStart(ctx context.Context, cfg Options, source *Source, p *runner.ProtocolRunner, t *hubclient.ControlClient, token string, state lineage.State, run lineage.Run, snap lineage.Snapshot, items map[string]sessions.Session) error {
	type local struct {
		copy lineage.Copy
		item sessions.Session
	}
	var resumeLocal *local
	collectCandidates := func(byID map[string]sessions.Session) []local {
		out := []local{}
		known := map[string]bool{}
		for _, c := range snap.Copies {
			if c.LineageID != state.ID || c.DeviceID != run.Runtime.DeviceID {
				continue
			}
			id := c.ID
			if c.HomeID != "" {
				id = runner.PhysicalCopyID(c.DeviceID, c.HomeID, c.FileInstanceID, c.NativeKey)
			}
			if v, ok := byID[id]; ok {
				out = append(out, local{c, v})
				known[id] = true
			}
		}
		for id, line := range p.Selection {
			if line != state.ID || known[id] {
				continue
			}
			if v, ok := byID[id]; ok {
				out = append(out, local{lineage.Copy{ID: id, DeviceID: run.Runtime.DeviceID, NativeKey: v.Key, LineageID: state.ID}, v})
			}
		}
		return out
	}
	candidates := collectCandidates(items)
	if len(candidates) == 0 && source != nil {
		hasDeviceCopy := false
		for _, c := range snap.Copies {
			if c.LineageID == state.ID && c.DeviceID == run.Runtime.DeviceID {
				hasDeviceCopy = true
				break
			}
		}
		if hasDeviceCopy {
			// Refresh the local catalog on demand so a newly flushed or
			// restarted Runner does not miss its own native copy and report a
			// spurious checkpoint_lag.
			if scanErr := source.Scan(ctx, run.Runtime.DeviceID); scanErr == nil {
				if refreshed, _, snapErr := source.Snapshot(ctx, run.Runtime.DeviceID); snapErr == nil {
					freshItems := map[string]sessions.Session{}
					for _, item := range refreshed {
						if id, idErr := runner.CandidateID(run.Runtime.DeviceID, item); idErr == nil {
							freshItems[id] = item
						}
					}
					candidates = collectCandidates(freshItems)
				}
			}
		}
	}
	selectedCheckpoint := state.Checkpoints[state.RestorableCheckpoint]
	if run.RestoreCheckpointID != "" {
		selectedCheckpoint = state.Checkpoints[run.RestoreCheckpointID]
	}
	path := run.WorkspacePath
	if path == "" && !run.CreateWorkspace {
		path = state.DeviceWorkspaces[run.Runtime.DeviceID]
	}
	bind := func(path string) error {
		_, err := t.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "workspace.bind", Runtime: run.Runtime, LineageID: state.ID, RunID: run.ID, RequestID: fmt.Sprintf("workspace-%s-%d", run.ID, run.PreparationAttempt), WorkspacePath: path})
		return err
	}
	for _, candidate := range candidates {
		if bound := state.DeviceCopies[run.Runtime.DeviceID]; bound != "" && candidate.copy.ID != bound {
			continue
		}
		if run.CreateWorkspace || (path != "" && !SameSessionWorkspace(ctx, run.Runtime.DeviceID, path, candidate.item.CWD)) {
			continue
		}
		if run.WorkspaceMode == "worktree" {
			break
		}
		matches, err := p.CanResumeLocal(ctx, candidate.item, candidate.copy, state)
		if err != nil {
			return err
		}
		if !matches {
			continue
		}
		if err = p.SyncCopy(ctx, candidate.item, &state, map[string]lineage.Copy{candidate.copy.ID: candidate.copy}, true); err != nil {
			return err
		}
		fresh, err := t.ProtocolSnapshot(ctx, token)
		if err != nil {
			return err
		}
		for _, s := range fresh.States {
			if s.ID == state.ID {
				state = s
				break
			}
		}
		if selectedCheckpoint.Workspace == nil {
			// A direct resume in the original directory needs no mapping; clear
			// a note left by an earlier cross-Runner restore.
			if err := writeManagedPathNote(cfg.DataDir, candidate.copy.HomeID, "", candidate.item.CWD); err != nil {
				return err
			}
			if err := bind(candidate.item.CWD); err != nil {
				return err
			}
			return p.Reserve(ctx, state, candidate.copy, run.ID, run.RecoveryConfirmed)
		}
		// Preserve the current native conversation while still integrating the
		// frozen source code. Equal native history says nothing about Git HEAD.
		resumeLocal = &candidate
		break
	}
	hasCopy := false
	for _, c := range snap.Copies {
		if c.LineageID == state.ID {
			hasCopy = true
		}
	}
	initialize := state.HistoryHead == lineage.EmptyHead() && !hasCopy
	if !initialize && resumeLocal == nil {
		if err := lineage.CheckRestoreCheckpoint(&state, selectedCheckpoint.ID); err != nil {
			return err
		}
	}
	agent := state.Agent
	if agent == "" && cfg.Agents != nil {
		agent = cfg.Agents.InferAgent(state.ID)
	}
	cwd := filepath.Join(cfg.DataDir, "runner", "workspaces", ManagedDirectoryKey(state.ID))
	home := filepath.Join(cfg.DataDir, "runner", "homes", ManagedDirectoryKey(state.ID), agent)
	if cfg.Agents != nil {
		home = cfg.Agents.NativeHome(agent, home)
	}
	for _, c := range snap.Copies {
		if c.ID == state.DeviceCopies[run.Runtime.DeviceID] && c.DeviceID == run.Runtime.DeviceID && c.LineageID == state.ID && c.HomeID != "" {
			home = c.HomeID
		}
	}
	observed := state.Lease != nil && state.Lease.Mode == "observed" &&
		state.Lease.Runtime == run.Runtime && state.Lease.CopyID == state.DeviceCopies[run.Runtime.DeviceID]
	if err := checkStopBeforeWorkspaceBind(state, run, observed, resumeLocal != nil); err != nil {
		return err
	}
	codeCheckpoint := selectedCheckpoint
	if run.CodeCheckpointID != "" {
		codeCheckpoint = state.Checkpoints[run.CodeCheckpointID]
	}
	if w := codeCheckpoint.Workspace; w != nil {
		if !lineage.CanAttemptRestore(codeCheckpoint) {
			return lineage.ErrCheckpointUnverified
		}
		// An imported session can already have its own physical copy here.
		if path == "" && !run.CreateWorkspace {
			for _, candidate := range candidates {
				if w := gitmeta.ProbeDirectory(ctx, run.Runtime.DeviceID, candidate.item.CWD); w.IsGit && w.RepoKey == selectedCheckpoint.Workspace.RepoKey {
					path = w.WorktreeRoot
					break
				}
			}
		}
		repo, err := CheckpointRepository(ctx, cfg.DataDir, state.ID, run.Runtime.DeviceID, path, *w)
		if err != nil {
			return err
		}
		cwd = repo
		if !filepath.IsLocal(filepath.FromSlash(w.Subdir)) {
			return fmt.Errorf("检查点子目录无效")
		}
		ref := WorkspaceRef(w.SourceLineage, codeCheckpoint.ID)
		if err := gitcheckpoint.Verify(ctx, repo, w.Remote, ref, w.Commit); err != nil {
			return err
		}
		if run.WorkspaceMode == "worktree" {
			if run.SourceRunID != "" {
				prior := state.Runs[run.SourceRunID]
				if prior.Integration != nil {
					if err := gitcheckpoint.AbortIntegration(ctx, repo, IntegrationReceipt(cfg.DataDir, prior.ID)); err != nil {
						return err
					}
				}
			}
			targetDir := filepath.Join(cfg.DataDir, "runner", "project-worktrees", ManagedDirectoryKey(state.ID), ManagedDirectoryKey(run.ID))
			if err := gitcheckpoint.EnsureWorktree(ctx, repo, targetDir, w.Commit); err != nil {
				return err
			}
			cwd = targetDir
		}
		integration, err := gitcheckpoint.Integrate(ctx, cwd, IntegrationReceipt(cfg.DataDir, run.ID), w.Commit)
		if err != nil {
			return err
		}
		// Declared Hub-stored assets are written before the worktree is reported
		// restored, so a failed download can never look like a complete restore.
		if err := materializeSupplements(ctx, CheckpointDownloader(cfg.DataDir, cfg.HubURL, token, state.ID), cwd, w.Supplements); err != nil {
			return err
		}
		_, err = t.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "workspace.integration", Runtime: run.Runtime, LineageID: state.ID, RunID: run.ID, RequestID: fmt.Sprintf("integration-%s-%d", run.ID, run.PreparationAttempt), Integration: &sessions.CodeIntegration{Status: integration.Status, Message: integration.Message, Before: integration.Before, Target: integration.Target, Result: integration.Result, Conflicts: integration.Conflicts, At: integration.At}})
		if err != nil {
			return err
		}
		// The source is verified before merging; the resulting tree may include
		// local commits or conflicts and must not be compared to the source tree.
		_, err = t.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "worktree.report", Runtime: run.Runtime, LineageID: state.ID, RunID: run.ID, RequestID: fmt.Sprintf("worktree-%s-%d", run.ID, run.PreparationAttempt), Worktree: &lineage.RunWorktree{Bound: true, RepositoryPath: repo, CheckpointID: codeCheckpoint.ID, Path: cwd, Status: "restored"}})
		if err != nil {
			return err
		}
		sub := filepath.Join(cwd, filepath.FromSlash(w.Subdir))
		resolved, err := filepath.EvalSymlinks(sub)
		if err != nil {
			return err
		}
		base, err := filepath.EvalSymlinks(cwd)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, resolved)
		if err != nil || !filepath.IsLocal(rel) {
			return fmt.Errorf("检查点子目录越界")
		}
		path = cwd
		cwd = resolved
	} else if path != "" {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("请输入目标 Runner 上的绝对路径")
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("目标 Runner 上的工作区目录不存在，请重新选择")
		}
		if err := checkWorkspaceRepo(ctx, run.Runtime.DeviceID, state.RepoKey, path); err != nil {
			return err
		}
		cwd = filepath.Clean(path)
	}
	// A directory snapshot can only be unpacked into an empty directory. When
	// the recorded managed workspace already has files, bind a fresh managed
	// workspace for this run instead of overwriting it or failing the start.
	if !initialize && resumeLocal == nil &&
		(run.CreateWorkspace ||
			(selectedCheckpoint.Code != nil && selectedCheckpoint.Code.Kind == codecheckpoint.KindDirectory)) {
		if fresh, changed := freshManagedRestorePath(cfg.DataDir, state.ID, run.ID, cwd); changed {
			cwd, path = fresh, fresh
		}
	}
	if err := os.MkdirAll(cwd, 0700); err != nil {
		return err
	}
	if path == "" {
		path = cwd
	}
	if err := bind(path); err != nil {
		return err
	}
	if resumeLocal != nil {
		fresh, err := t.ProtocolState(ctx, token, state.ID)
		if err != nil {
			return err
		}
		if err := writeManagedPathNote(cfg.DataDir, home, "", cwd); err != nil {
			return err
		}
		return p.Reserve(ctx, fresh, resumeLocal.copy, run.ID, run.RecoveryConfirmed)
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	if err := prepareNativeHome(cfg, agent, home); err != nil {
		return err
	}

	if initialize {
		if err := writeManagedPathNote(cfg.DataDir, home, "", cwd); err != nil {
			return err
		}
		return p.Initialize(ctx, state.ID, run.ID, agent, home, cwd, run.RecoveryConfirmed)
	}
	cp := selectedCheckpoint
	if cp.ID == "" {
		return lineage.ErrCheckpointLag
	}
	// Preparation is an attempt. It is prechecked against the restorable checkpoint and never
	// requires accepted proof. Execution re-verifies the native package, code, lease and copy.
	if err := lineage.CheckRestoreCheckpoint(&state, cp.ID); err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(filepath.Join(cfg.DataDir, "runner"), "hub-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	client := &hubclient.BlobClient{HubURL: cfg.HubURL, Token: token, DownloadPrefix: "/api/hub/sessions/" + state.ID + "/objects/"}
	download := CachedCheckpointDownload(cfg.DataDir, client)
	if cp.Workspace == nil {
		if cfg.CheckpointRestorer == nil {
			return fmt.Errorf("Runner 缺少检查点恢复能力")
		}
		if err = cfg.CheckpointRestorer.RestoreBound(ctx, download, scratch, cp, cwd); err != nil {
			return err
		}
	}
	manifestPath := filepath.Join(scratch, "manifest.json")
	if err = download(ctx, cp.Manifest, manifestPath); err != nil {
		return err
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	engine := cfg.recoveryEngine()
	manifest, err := engine.ReadManifest(raw)
	if err != nil {
		return err
	}
	if manifest.Agent != agent {
		return fmt.Errorf("检查点 Agent 类型不匹配")
	}
	// The restored native session may move to a different absolute path on this
	// Runner. Leave the mapping where the terminal worker can hand it to the
	// Agent as resume context.
	if err := writeManagedPathNote(cfg.DataDir, home, manifest.SourceCWD, cwd); err != nil {
		return err
	}
	bin := ""
	if cfg.Agents != nil {
		bin = cfg.Agents.Executable(agent)
	}
	target, err := engine.ProbeTargetFor(ctx, agent, bin, home)
	if err != nil {
		return err
	}
	target.CWD = cwd
	target.ReplaceExisting = true
	staged, err := engine.Stage(ctx, manifest, scratch, download)
	if err != nil {
		return fmt.Errorf("原生恢复失败：%w", err)
	}
	plan, err := engine.PlanRestore(manifest, staged, target)
	if err != nil {
		return fmt.Errorf("原生恢复失败：%w", err)
	}
	if err = engine.ApplyRestore(ctx, plan); err != nil {
		return fmt.Errorf("原生恢复失败：%w", err)
	}
	// Returning to a previously used workspace can be a byte-identical restore.
	// Catalog discovery chooses the newest native file per UUID, so activate
	// that verified destination even when ApplyRestore did not rewrite it.
	adapter, _ := engine.For(agent)
	for _, file := range plan.Files {
		if file.Kind == adapter.MainKind() && file.Skip {
			now := time.Now()
			if err := os.Chtimes(file.Dst, now, now); err != nil {
				return err
			}
		}
	}
	cat := sessionfs.New([]sessions.Root{{Agent: agent, Home: home}}, cfg.Agents.Transcripts()...)
	cat.DerivedDir = sessionfs.DerivedBase(cfg.DataDir)
	restored, _ := cat.Refresh()
	var item sessions.Session
	for _, v := range restored {
		if v.ID == manifest.NativeSessionID && pathidentity.SameExisting(v.CWD, target.CWD) {
			item = v
			break
		}
	}
	if item.File == "" {
		return fmt.Errorf("恢复后未找到目标原生会话")
	}
	source.Remember(item)
	instance, err := runner.CopyInstanceID(item)
	if err != nil {
		return err
	}
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		return err
	}
	c := lineage.Copy{ID: runner.PhysicalCopyID(run.Runtime.DeviceID, canonical, instance, item.Key), DeviceID: run.Runtime.DeviceID, HomeID: canonical, FileInstanceID: instance, NativeKey: item.Key, LineageID: state.ID}
	if err = p.RegisterCopy(ctx, c); err != nil {
		return err
	}
	p.Selection[c.ID] = state.ID
	// A second restore on this Runner creates a new native copy. Release the
	// old copy's observation claim before reserving the new one.
	fresh, err := t.ProtocolState(ctx, token, state.ID)
	if err != nil {
		return err
	}
	if fresh.HistoryHead != state.HistoryHead {
		return lineage.ErrCheckpointLag
	}
	if err := lineage.CheckRestoreCheckpoint(&fresh, cp.ID); err != nil {
		return err
	}
	if lease := fresh.Lease; lease != nil && lease.Mode == "observed" && lease.Runtime == run.Runtime && lease.CopyID != c.ID {
		_, err = t.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "observer.release", Runtime: run.Runtime, LineageID: state.ID, Copy: lineage.Copy{ID: lease.CopyID}, Claim: lease.Claim, RequestID: "release-" + lease.LeaseID + "-" + fmt.Sprint(run.PreparationAttempt)})
		if err != nil {
			return err
		}
		fresh.Lease = nil
	}
	state = fresh
	return p.Reserve(ctx, state, c, run.ID, run.RecoveryConfirmed)
}

// discoverNewSession picks the session a just-started launch created. A
// caller-chosen ID names it exactly, which is the only safe rule when the
// native home holds other sessions (a shared store such as OpenCode). Without
// one, the launch must have produced exactly one new session in its home.
func discoverNewSession(items []sessions.Session, preassigned string) (sessions.Session, bool, error) {
	return discoverNewSessionWithSnapshot(items, preassigned, false, nil)
}

func discoverNewSessionWithSnapshot(items []sessions.Session, preassigned string, discoveryReady bool, knownIDs []string) (sessions.Session, bool, error) {
	if preassigned != "" {
		for _, item := range items {
			if item.ID == preassigned {
				return item, true, nil
			}
		}
		// The Agent has not created the session yet; a later step retries.
		return sessions.Session{}, false, nil
	}
	candidates := items
	if discoveryReady {
		known := make(map[string]struct{}, len(knownIDs))
		for _, id := range knownIDs {
			if id != "" {
				known[id] = struct{}{}
			}
		}
		filtered := make([]sessions.Session, 0, len(items))
		for _, item := range items {
			if _, ok := known[item.ID]; !ok {
				filtered = append(filtered, item)
			}
		}
		candidates = filtered
	}
	if len(candidates) > 1 {
		return sessions.Session{}, false, fmt.Errorf("初始化目录出现多份原生会话，拒绝猜测身份")
	}
	if len(candidates) == 0 {
		return sessions.Session{}, false, nil
	}
	return candidates[0], true, nil
}

// checkWorkspaceRepo validates one explicitly chosen workspace directory
// against the session's repository identity. Only a Git session requires a
// Git directory: its workspace must be the same repository (a subdirectory is
// accepted through the worktree root). A session without a Git repository
// (for example one created on the Hub) may use any existing plain directory,
// which is what the workspace design allows.
func checkWorkspaceRepo(ctx context.Context, device, repoKey, path string) error {
	if !strings.HasPrefix(repoKey, "git:") {
		return nil
	}
	w := gitmeta.ProbeDirectory(ctx, device, path)
	if !w.IsGit || w.RepoKey != repoKey {
		return fmt.Errorf("请选择与会话匹配的本地 Git 仓库")
	}
	return nil
}

func CheckpointRepository(ctx context.Context, dataDir, lineageID, device, path string, cp sessions.WorkspaceCheckpoint) (string, error) {
	if path == "" {
		path = filepath.Join(dataDir, "runner", "repositories", ManagedDirectoryKey(lineageID))
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			if err := gitcheckpoint.CreateBacking(ctx, path, cp); err != nil {
				return "", err
			}
		} else if err != nil {
			return "", err
		}
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("请输入目标 Runner 上的仓库绝对路径")
	}
	w := gitmeta.ProbeDirectory(ctx, device, path)
	if !w.IsGit || w.RepoKey != cp.RepoKey {
		return "", fmt.Errorf("目标 Runner 上的路径不存在或与会话的 Git 仓库不匹配，请重新选择")
	}
	return w.WorktreeRoot, nil
}

// Only this Runner's own configuration is reused. These files never enter CAS.
func prepareNativeHome(cfg Options, agent, home string) error {
	source := ""
	names := []string(nil)
	if cfg.Agents != nil {
		source = cfg.Agents.Home(agent)
		names = cfg.Agents.HomeFiles(agent)
	}
	if source == "" || len(names) == 0 {
		return nil
	}
	for _, name := range names {
		src := filepath.Join(source, name)
		info, err := os.Lstat(src)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > 16<<20 {
			continue
		}
		dst := filepath.Join(home, name)
		if _, err = os.Stat(dst); err == nil {
			continue
		}
		raw, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err = atomicfile.Write(dst, raw); err != nil {
			return err
		}
	}
	return nil
}

func WorkspaceRef(lineageID, cpID string) string {
	return "refs/agentrepo/checkpoints/" + ManagedDirectoryKey(lineageID) + "/" + ManagedDirectoryKey(cpID)
}

func checkStopBeforeWorkspaceBind(state lineage.State, run lineage.Run, observed, hasLocalResume bool) error {
	for _, previous := range state.Runs {
		if previous.ID == run.ID {
			continue
		}
		switch previous.State {
		case "pending", "starting", "initializing", "running", "stopping":
			return fmt.Errorf("会话尚未确认停止，不能更新绑定目录")
		case "stop_unknown":
			// Confirmed recovery on a different device or after a Runner
			// restart (new runtime) prepares this runtime's workspace without
			// blocking on an old, fenced runtime's unknown run. Hub checks
			// policy before issuing the intent and again at reserve.
			if run.RecoveryConfirmed && previous.Runtime != run.Runtime {
				continue
			}
			// A local resume or an observed copy is current even when an older
			// runtime left an unknown run. The old process is not this runtime;
			// the local copy is the binding authority.
			if observed || (hasLocalResume && previous.Runtime != run.Runtime) {
				continue
			}
			return fmt.Errorf("会话尚未确认停止，不能更新绑定目录")
		}
	}
	return nil
}
