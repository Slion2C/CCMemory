package runnerengine

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/transport/hubclient"
)

func maintainCheckpointWorkspaces(ctx context.Context, dataDir string, transport *hubclient.ControlClient, token string, rt lineage.Runtime, states []lineage.State, spaces []sessions.RepoWorkspace, auditAfter map[string]time.Time) error {
	for _, state := range states {
		for _, run := range state.Runs {
			if run.Runtime.DeviceID != rt.DeviceID || run.Worktree == nil || run.Worktree.Bound || run.Worktree.Status == "removed" || (run.State != "stopped" && run.State != "not_started" && run.State != "failed") {
				continue
			}
			key := "worktree/" + run.ID
			status := run.Worktree.Status
			cleanup := status == "cleanup_requested" || status == "discard_requested"
			bound := false
			for _, other := range states {
				if other.DeviceWorkspaces[rt.DeviceID] == run.Worktree.Path {
					bound = true
					break
				}
			}
			if bound {
				continue
			}
			if !cleanup && time.Now().Before(auditAfter[key]) {
				continue
			}
			auditAfter[key] = time.Now().Add(time.Minute)
			dest := filepath.Join(dataDir, "runner", "worktrees", ManagedDirectoryKey(run.ID))
			cp := state.Checkpoints[run.Worktree.CheckpointID]
			if cp.Workspace == nil || dest != run.Worktree.Path {
				continue
			}
			repositories := spaces
			if path := run.Worktree.RepositoryPath; path != "" {
				repositories = []sessions.RepoWorkspace{gitmeta.ProbeDirectory(ctx, rt.DeviceID, path)}
			}
			for _, s := range repositories {
				if !s.IsGit || s.RepoKey != cp.Workspace.RepoKey {
					continue
				}
				next := "clean"
				if status == "discard_requested" && !time.Now().Before(run.Worktree.DiscardUntil) {
					next = "blocked"
				} else if cleanup {
					safe := status == "discard_requested" || (lineage.RecoveryAuthorized(cp) && gitcheckpoint.Verify(ctx, s.WorktreeRoot, cp.Workspace.Remote, WorkspaceRef(cp.Workspace.SourceLineage, cp.ID), cp.Workspace.Commit) == nil)
					next = "blocked"
					if safe {
						err := gitcheckpoint.Remove(ctx, s.WorktreeRoot, dest, cp.Workspace.Commit, status == "discard_requested")
						latest := state.Checkpoints[state.RecoverableCheckpoint]
						if err != nil && status == "cleanup_requested" && latest.Workspace != nil && lineage.RecoveryAuthorized(latest) && latest.Workspace.RepoKey == s.RepoKey && latest.ID != cp.ID {
							if gitcheckpoint.Verify(ctx, s.WorktreeRoot, latest.Workspace.Remote, WorkspaceRef(latest.Workspace.SourceLineage, latest.ID), latest.Workspace.Commit) == nil {
								err = gitcheckpoint.RemoveSaved(ctx, s.WorktreeRoot, dest, cp.Workspace.Commit, latest.Workspace.Commit)
							}
						}
						if err == nil {
							next = "removed"
						}
					}
				} else if err := gitcheckpoint.CheckClean(ctx, s.WorktreeRoot, dest, cp.Workspace.Commit); err != nil {
					next = "modified"
					if status == "blocked" {
						next = status
					}
				}
				if next != status {
					update := *run.Worktree
					update.Status = next
					_, err := transport.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "worktree.report", LineageID: state.ID, Runtime: rt, RunID: run.ID, RequestID: fmt.Sprintf("worktree-%d", time.Now().UnixNano()), Worktree: &update})
					if err != nil && ctx.Err() != nil {
						return ctx.Err()
					}
				}
				break
			}
		}
		for _, cp := range state.Checkpoints {
			if cp.Workspace == nil || (cp.Recoverability != "git_pending" && cp.Recoverability != "git_unavailable" && cp.Recoverability != "deleting") {
				continue
			}
			key := state.ID + "/" + cp.ID
			if time.Now().Before(auditAfter[key]) {
				continue
			}
			repositories := spaces
			if path := state.DeviceWorkspaces[rt.DeviceID]; path != "" {
				auditAfter[key] = time.Now().Add(time.Minute)
				repositories = append([]sessions.RepoWorkspace{gitmeta.ProbeDirectory(ctx, rt.DeviceID, path)}, spaces...)
			}
			for _, w := range repositories {
				if !w.IsGit || w.RepoKey != cp.Workspace.RepoKey {
					continue
				}
				auditAfter[key] = time.Now().Add(time.Minute)
				if cp.Recoverability == "deleting" {
					if cp.Claim.Runtime.DeviceID != rt.DeviceID {
						break
					}
					err := gitcheckpoint.Discard(ctx, w.WorktreeRoot, cp.Workspace.Remote, WorkspaceRef(state.ID, cp.ID), cp.Workspace.Commit)
					if err == nil {
						_, err = transport.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "checkpoint.discarded", LineageID: state.ID, Runtime: rt, CheckpointID: cp.ID, RequestID: "discard-" + cp.ID + "-" + rt.ID})
					}
					if err != nil && ctx.Err() != nil {
						return ctx.Err()
					}
					break
				}
				stage := "verified"
				probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				err := gitcheckpoint.Verify(probeCtx, w.WorktreeRoot, cp.Workspace.Remote, WorkspaceRef(cp.Workspace.SourceLineage, cp.ID), cp.Workspace.Commit)
				cancel()
				if err != nil {
					stage = "git_unavailable"
				}
				_, err = transport.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "checkpoint.audit", LineageID: state.ID, Runtime: rt, CheckpointID: cp.ID, Stage: stage, RequestID: fmt.Sprintf("audit-%s-%d", cp.ID, time.Now().UnixNano())})
				if err != nil && ctx.Err() != nil {
					return ctx.Err()
				}
				break
			}
		}
	}
	return nil
}
