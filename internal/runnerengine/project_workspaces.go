package runnerengine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/transport/hubclient"
)

func IntegrationReceipt(dataDir, runID string) string {
	return filepath.Join(dataDir, "runner", "integrations", ManagedDirectoryKey(runID)+".json")
}

func SameSessionWorkspace(ctx context.Context, device, path, cwd string) bool {
	equal := func(a, b string) bool {
		a, b = filepath.Clean(a), filepath.Clean(b)
		if runtime.GOOS == "windows" {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	if equal(path, cwd) {
		return true
	}
	w := gitmeta.ProbeDirectory(ctx, device, cwd)
	if !w.IsGit {
		return false
	}
	root, e := filepath.EvalSymlinks(w.WorktreeRoot)
	if e != nil {
		return false
	}
	selected, e := filepath.EvalSymlinks(path)
	return e == nil && equal(root, selected)
}

func ReportIntegrationAbort(ctx context.Context, dataDir string, t *hubclient.ControlClient, token string, rt lineage.Runtime, id string, r lineage.Run) error {
	stage, message := "done", "已撤销本次未完成的自动合并；已完成的合并保留"
	path := r.WorkspacePath
	if r.Worktree != nil {
		path = r.Worktree.Path
	}
	receipt := IntegrationReceipt(dataDir, r.ID)
	if _, err := os.Stat(receipt); os.IsNotExist(err) {
		if r.Integration != nil || r.Worktree != nil {
			stage, message = "failed", "缺少本次合并收据，无法安全撤销；已保留现场"
		} else {
			message = "本次尚未开始合并"
		}
	} else if err != nil {
		stage, message = "failed", err.Error()
	} else if err = gitcheckpoint.AbortIntegration(ctx, path, receipt); err != nil {
		stage, message = "failed", err.Error()
	}
	_, err := t.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "workspace.aborted", Runtime: rt, LineageID: id, RunID: r.ID, Stage: stage, Detail: message, RequestID: fmt.Sprintf("abort-%s-%d-%s", r.ID, r.AbortAttempt, rt.ID)})
	return err
}

func ReportProjectWorkspaces(ctx context.Context, t *hubclient.ControlClient, token string, rt lineage.Runtime) error {
	catalog, err := t.Projects(ctx, token)
	if err != nil {
		return err
	}
	var reports []lineage.ProjectWorkspace
	for _, w := range catalog.Workspaces {
		if w.DeviceID != rt.DeviceID {
			continue
		}
		w.Status = "failed"
		w.Error = "工作区目录不存在或不是 Git 仓库"
		if filepath.IsAbs(w.Path) {
			probe := gitmeta.ProbeDirectory(ctx, rt.DeviceID, w.Path)
			if probe.IsGit {
				matched := false
				for _, key := range catalog.Projects[w.ProjectID].RepoKeys {
					if key == probe.RepoKey {
						matched = true
					}
				}
				if matched {
					root, e := filepath.EvalSymlinks(probe.WorktreeRoot)
					if e != nil {
						return e
					}
					w.Path = root
					w.CommonDir = probe.CommonDir
					w.Head = probe.HeadSHA
					w.Dirty = !probe.Clean
					w.Kind = "repository"
					if info, e := os.Stat(filepath.Join(root, ".git")); e == nil && !info.IsDir() {
						w.Kind = "worktree"
					}
					w.Status = "available"
					w.Error = ""
				} else {
					w.Error = "目录的仓库身份与项目不匹配"
				}
			} else if LocalDirectoryProject(catalog.Projects[w.ProjectID]) {
				if info, e := os.Stat(w.Path); e == nil && info.IsDir() {
					w.Status = "available"
					w.Kind = "directory"
					w.Error = ""
				}
			}
		}
		reports = append(reports, w)
	}
	if len(reports) == 0 {
		return nil
	}
	return t.ReportWorkspaces(ctx, token, rt, reports)
}

func LocalDirectoryProject(p lineage.Project) bool {
	if len(p.RepoKeys) == 0 {
		return false
	}
	for _, key := range p.RepoKeys {
		if strings.HasPrefix(key, "git:") {
			return false
		}
	}
	return true
}
