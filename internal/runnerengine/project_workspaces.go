package runnerengine

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/platform/safefs"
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

func ReportProjectWorkspaces(ctx context.Context, t *hubclient.ControlClient, token string, rt lineage.Runtime, dataDir string) error {
	catalog, err := t.Projects(ctx, token)
	if err != nil {
		return err
	}
	var reports []lineage.ProjectWorkspace
	managedRoot := filepath.Join(dataDir, "runner", "workspaces")
	for _, w := range catalog.Workspaces {
		if w.DeviceID != rt.DeviceID {
			continue
		}
		w.Managed = dataDir != "" && safefs.WithinOrEqual(managedRoot, w.Path)
		w.Status = "failed"
		w.Error = "工作区目录不存在或不是 Git 仓库"
		if filepath.IsAbs(w.Path) {
			probe := gitmeta.ProbeDirectory(ctx, rt.DeviceID, w.Path)
			if probe.IsGit {
				// The registered device + path is the workspace's identity. A
				// directory can become a Git repository after it was registered;
				// report the probed key so the Hub can add it to the project's
				// aliases instead of failing the workspace forever.
				root, e := filepath.EvalSymlinks(probe.WorktreeRoot)
				if e != nil {
					return e
				}
				w.Path = root
				w.CommonDir = probe.CommonDir
				w.Head = probe.HeadSHA
				w.Dirty = !probe.Clean
				w.Kind = "repository"
				w.RepoKey = probe.RepoKey
				if info, e := os.Stat(filepath.Join(root, ".git")); e == nil && !info.IsDir() {
					w.Kind = "worktree"
				}
				w.Status = "available"
				w.Error = ""
			} else if LocalDirectoryProject(catalog.Projects[w.ProjectID]) {
				if info, e := os.Stat(w.Path); e == nil && info.IsDir() {
					w.Status = "available"
					w.Kind = "directory"
					w.Error = ""
					w.Files, w.Empty = directoryWorkspaceContent(w.Path)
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

// directoryWorkspaceContent probes a non-Git workspace without reading file
// contents. It stops at 1000 files; the UI only needs "has files" and an
// approximate count for the source-Runner recommendation.
func directoryWorkspaceContent(root string) (int, bool) {
	files := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		reason, reasonErr := codecheckpoint.DirectoryExcludedReason(rel)
		if reasonErr != nil {
			return nil
		}
		if reason != "" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		files++
		if files >= 1000 {
			return filepath.SkipAll
		}
		return nil
	})
	return files, files == 0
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
