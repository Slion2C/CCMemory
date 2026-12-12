package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/devices"
)

const (
	workspaceInitPreview = 20 * time.Second
	workspaceInitExecute = 2 * time.Minute
)

var branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,120}$`)

// handleWorkspaceInit previews or initializes a Git repository in one workspace.
// The wizard always previews first; execute only writes .git (plus an optional
// project .gitignore the operator explicitly asked for).
func (c *Client) handleWorkspaceInit(req devices.WorkspaceInit) devices.WorkspaceInit {
	res := devices.WorkspaceInit{RequestID: req.RequestID}
	path, err := workspaceInitPath(req.Path)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	timeout := workspaceInitPreview
	if req.Mode == "execute" {
		timeout = workspaceInitExecute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err = inspectWorkspaceInit(ctx, path, req)
	if err != nil {
		res.Error = err.Error()
	}
	return res
}

func inspectWorkspaceInit(ctx context.Context, path string, req devices.WorkspaceInit) (devices.WorkspaceInit, error) {
	res := devices.WorkspaceInit{RequestID: req.RequestID}
	if _, err := exec.LookPath("git"); err != nil {
		return res, errors.New("这台 Runner 没有安装 Git，无法初始化仓库")
	}
	if root, exists, err := gitTopLevel(ctx, path); err != nil {
		return res, err
	} else if exists {
		res.Exists, res.RepoRoot = true, root
		return res, nil
	}
	files, total, excluded, err := previewWorkspaceInit(path)
	if err != nil {
		return res, err
	}
	res.Files, res.TotalBytes, res.Excluded = files, total, excluded
	if req.Mode != "execute" {
		return res, nil
	}
	if files == 0 {
		return res, errors.New("工作区为空，暂不初始化 Git")
	}
	if err := executeWorkspaceInit(ctx, path, req); err != nil {
		return res, err
	}
	if root, exists, err := gitTopLevel(ctx, path); err == nil && exists {
		res.RepoRoot = root
	}
	res.BranchResult, _ = gitOutput(ctx, path, "rev-parse", "--abbrev-ref", "HEAD")
	res.Commit, _ = gitOutput(ctx, path, "rev-parse", "HEAD")
	return res, nil
}

func workspaceInitPath(raw string) (string, error) {
	target := strings.TrimSpace(raw)
	if target == "" || strings.ContainsAny(target, "\x00\r\n") {
		return "", errors.New("工作区路径无效")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("无法解析工作区路径：%v", err)
	}
	abs = filepath.Clean(abs)
	info, err := os.Lstat(abs)
	if err != nil {
		return "", fmt.Errorf("无法访问工作区：%v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("工作区路径不是普通目录")
	}
	return abs, nil
}

func gitTopLevel(ctx context.Context, dir string) (string, bool, error) {
	out, err := gitCombined(ctx, dir, "rev-parse", "--show-toplevel")
	if err == nil {
		return strings.TrimSpace(out), true, nil
	}
	if isGitExit(err) {
		return "", false, nil
	}
	return "", false, fmt.Errorf("无法检查 Git 仓库：%v", err)
}

func previewWorkspaceInit(root string) (int, int64, []string, error) {
	limits := codecheckpoint.DefaultLimits()
	var files int
	var total int64
	excluded := []string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		reason, err := codecheckpoint.DirectoryExcludedReason(rel)
		if err != nil {
			return err
		}
		if reason != "" {
			if len(excluded) < 20 {
				excluded = append(excluded, rel+" ("+reason+")")
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%s 是链接或特殊文件，不能进入检查点", rel)
		}
		if info.Size() > limits.MaxFileBytes {
			return fmt.Errorf("%s 超过单文件大小上限", rel)
		}
		total += info.Size()
		if total > limits.MaxTotalBytes {
			return fmt.Errorf("工作区总大小超过检查点上限")
		}
		files++
		if files > limits.MaxFiles {
			return fmt.Errorf("文件数超过检查点上限")
		}
		return nil
	})
	if err != nil {
		return 0, 0, nil, err
	}
	return files, total, excluded, nil
}

func executeWorkspaceInit(ctx context.Context, root string, req devices.WorkspaceInit) error {
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = "main"
	}
	if !branchPattern.MatchString(branch) || strings.Contains(branch, "..") {
		return errors.New("分支名无效")
	}
	if _, err := gitCombined(ctx, root, "init", "-q"); err != nil {
		return fmt.Errorf("git init 失败：%v", err)
	}
	if _, err := gitCombined(ctx, root, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("设置分支失败：%v", err)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		if current, _ := gitOutput(ctx, root, "config", "user.name"); current == "" {
			name = "AgentRepo"
		}
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		if current, _ := gitOutput(ctx, root, "config", "user.email"); current == "" {
			email = "agentrepo@localhost"
		}
	}
	if strings.ContainsAny(name+email, "\x00\r\n") {
		return errors.New("Git 身份包含非法字符")
	}
	if name != "" {
		if _, err := gitCombined(ctx, root, "config", "user.name", name); err != nil {
			return fmt.Errorf("设置 Git 身份失败：%v", err)
		}
	}
	if email != "" {
		if _, err := gitCombined(ctx, root, "config", "user.email", email); err != nil {
			return fmt.Errorf("设置 Git 身份失败：%v", err)
		}
	}
	infoDir := filepath.Join(root, ".git", "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return err
	}
	patterns := strings.Join(codecheckpoint.DirectoryExcludePatterns(), "\n") + "\n"
	if err := os.WriteFile(filepath.Join(infoDir, "exclude"), []byte(patterns), 0o644); err != nil {
		return err
	}
	if req.WriteGitignore {
		path := filepath.Join(root, ".gitignore")
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			content := "# AgentRepo: caches, credentials and Agent runtime state stay local.\n" + patterns
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				return err
			}
		}
	}
	if _, err := gitCombined(ctx, root, "add", "-A"); err != nil {
		return fmt.Errorf("git add 失败：%v", err)
	}
	if _, err := gitCombined(ctx, root, "commit", "-q", "-m", "chore: initial AgentRepo workspace snapshot"); err != nil {
		return fmt.Errorf("初始提交失败：%v", err)
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitCombined(ctx, dir, args...)
	return strings.TrimSpace(out), err
}

func gitCombined(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	hideWorkspaceInitCommand(cmd)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		return string(raw), &workspaceGitError{args: strings.Join(args, " "), err: err, output: strings.TrimSpace(string(raw))}
	}
	return string(raw), nil
}

type workspaceGitError struct {
	args   string
	err    error
	output string
}

func (e *workspaceGitError) Error() string {
	if e.output == "" {
		return "git " + e.args + " 失败：" + e.err.Error()
	}
	return "git " + e.args + " 失败：" + e.output
}

func (e *workspaceGitError) Unwrap() error { return e.err }

// isGitExit reports a normal non-zero Git exit (for example "not a repository").
func isGitExit(err error) bool {
	var exit *workspaceGitError
	if !errors.As(err, &exit) {
		return false
	}
	var ee *exec.ExitError
	return errors.As(exit.err, &ee)
}
