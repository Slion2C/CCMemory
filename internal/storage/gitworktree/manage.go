package gitworktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/platform/safefs"
)

// DefaultParent is the directory that receives new worktrees by default: a
// sibling of the repository, so an editor can open the result without digging
// through the AgentRepo data directory.
func DefaultParent(mainRoot string) string {
	mainRoot = filepath.Clean(strings.TrimSpace(mainRoot))
	return filepath.Join(filepath.Dir(mainRoot), filepath.Base(mainRoot)+"-worktrees")
}

// DefaultPath is the suggested directory for one branch or slug.
func DefaultPath(mainRoot, slug string) string {
	if slug = Slugify(slug); slug == "" {
		slug = "worktree"
	}
	return filepath.Join(DefaultParent(mainRoot), slug)
}

// Slugify converts a branch name or label into one safe path component. The
// rule is deliberately conservative: only letters, digits, dot, dash and
// underscore survive, and the result never starts or ends with a dot or dash.
func Slugify(value string) string {
	value = strings.TrimSpace(value)
	var out strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			out.WriteRune(r)
		default:
			out.WriteRune('-')
		}
	}
	slug := out.String()
	for strings.Contains(slug, "--") {
		slug = strings.ReplaceAll(slug, "--", "-")
	}
	slug = strings.Trim(slug, "-.")
	if slug == "" {
		return ""
	}
	if windowsReservedName(slug) {
		return "wt-" + slug
	}
	return slug
}

// windowsReservedName reports a device name Windows refuses as a directory.
func windowsReservedName(slug string) bool {
	base := slug
	if index := strings.IndexByte(base, '.'); index >= 0 {
		base = base[:index]
	}
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 {
		prefix := strings.ToUpper(base[:3])
		digit := base[3]
		if (prefix == "COM" || prefix == "LPT") && digit >= '1' && digit <= '9' {
			return true
		}
	}
	return false
}

// Create adds one linked worktree. The new directory must be outside every
// existing worktree and the shared Git directory, must not exist yet and must
// not sit below a link or junction.
func Create(ctx context.Context, req CreateRequest) (Worktree, error) {
	info, err := resolveRepository(ctx, req.RepoPath)
	if err != nil {
		return Worktree{}, err
	}
	entries, err := listWorktrees(ctx, info.root)
	if err != nil {
		return Worktree{}, err
	}
	mainRoot := info.root
	if len(entries) > 0 {
		mainRoot = entries[0].Path
	}
	branch := strings.TrimSpace(req.Branch)
	startPoint := strings.TrimSpace(req.StartPoint)
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(startPoint, "-") {
		return Worktree{}, invalidf("分支名与起始提交不能以 - 开头")
	}
	commit, err := resolveStartPoint(ctx, info.root, startPoint)
	if err != nil {
		return Worktree{}, err
	}
	target, err := resolveTarget(req.Path, mainRoot, branch, commit, entries, info.commonDir)
	if err != nil {
		return Worktree{}, err
	}
	if branch != "" {
		if err := validateBranch(ctx, info.root, branch, req.CreateBranch); err != nil {
			return Worktree{}, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return Worktree{}, invalidf("无法创建上级目录：%v", err)
	}
	args := []string{"worktree", "add"}
	commitish := commit
	switch {
	case branch != "" && req.CreateBranch:
		args = append(args, "-b", branch)
	case branch != "":
		// An existing branch is the commit-ish: `worktree add -- <path> <branch>`.
		commitish = branch
	default:
		args = append(args, "--detach")
	}
	if _, err := (repository{dir: info.root}).run(ctx, writeTimeout, append(args, "--", target, commitish)...); err != nil {
		return Worktree{}, classifyGitFailure(err, target)
	}
	stat, statErr := os.Stat(target)
	if statErr != nil || !stat.IsDir() {
		return Worktree{}, conflictf(ErrConflict, "Git 未创建 worktree 目录：%s", target)
	}
	created := Worktree{Path: target, Head: commit, Branch: branch, Detached: branch == ""}
	if status, err := (repository{dir: target}).text(ctx, readTimeout,
		"status", "--porcelain", "--untracked-files=normal"); err == nil {
		created.StatusKnown = true
		created.Dirty = status != ""
	}
	return created, nil
}

// resolveStartPoint resolves the requested commit-ish, defaulting to HEAD.
func resolveStartPoint(ctx context.Context, repoRoot, startPoint string) (string, error) {
	ref := "HEAD"
	if startPoint != "" {
		ref = startPoint
	}
	out, err := (repository{dir: repoRoot}).text(ctx, readTimeout, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil || out == "" {
		if ref == "HEAD" {
			return "", invalidf("仓库还没有可用的提交，请先完成一次提交再创建 worktree")
		}
		return "", invalidf("起始提交不存在：%s", startPoint)
	}
	return out, nil
}

// resolveTarget validates and normalizes the new worktree directory.
func resolveTarget(raw, mainRoot, branch, commit string, entries []Worktree, commonDir string) (string, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		slug := branch
		if slug == "" && len(commit) >= 7 {
			slug = commit[:7]
		}
		target = DefaultPath(mainRoot, slug)
	}
	if !filepath.IsAbs(target) {
		return "", invalidf("worktree 路径必须是绝对路径：%s", target)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", invalidf("无法解析 worktree 路径：%v", err)
	}
	target = filepath.Clean(abs)
	plain, err := safefs.PlainAbsolutePath(target, true)
	if err != nil {
		return "", conflictf(ErrConflict, "worktree 路径或其上级是链接或特殊文件：%s", target)
	}
	target = plain
	if _, err := os.Lstat(target); err == nil {
		return "", conflictf(ErrConflict, "目标路径已存在：%s", target)
	} else if !os.IsNotExist(err) {
		return "", conflictf(ErrConflict, "无法检查目标路径：%s", target)
	}
	for _, entry := range entries {
		switch {
		case pathidentity.SameNative(entry.Path, target):
			return "", conflictf(ErrConflict, "目标路径与已有 worktree 相同：%s", entry.Path)
		case safefs.WithinOrEqual(entry.Path, target):
			return "", conflictf(ErrConflict, "目标路径不能位于已有 worktree 内：%s", entry.Path)
		case safefs.WithinOrEqual(target, entry.Path):
			return "", conflictf(ErrConflict, "目标路径不能包含已有 worktree：%s", entry.Path)
		}
	}
	if commonDir != "" && safefs.WithinOrEqual(commonDir, target) {
		return "", conflictf(ErrConflict, "目标路径不能位于 Git 目录内：%s", commonDir)
	}
	if safefs.WithinOrEqual(mainRoot, target) {
		return "", conflictf(ErrConflict, "目标路径不能位于主工作树内：%s", mainRoot)
	}
	return target, nil
}

// validateBranch checks one branch name before Git sees it.
func validateBranch(ctx context.Context, repoRoot, branch string, create bool) error {
	r := repository{dir: repoRoot}
	if _, err := r.run(ctx, readTimeout, "check-ref-format", "--branch", branch); err != nil {
		return invalidf("分支名不合法：%s", branch)
	}
	exists := func() bool {
		_, err := r.text(ctx, readTimeout, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
		return err == nil
	}
	if create {
		if exists() {
			return conflictf(ErrConflict, "分支已存在：%s（请改名，或改为检出已有分支）", branch)
		}
		return nil
	}
	if !exists() {
		return invalidf("分支不存在：%s", branch)
	}
	return nil
}

// classifyGitFailure turns the common Git refusals into a readable conflict. It
// never hides the cause: the original Git diagnostic stays in the message.
func classifyGitFailure(err error, target string) error {
	text := gitFailureText(err)
	switch {
	case strings.Contains(text, "already checked out"), strings.Contains(text, "already used by worktree"):
		return conflictf(ErrConflict, "该分支已被其他 worktree 检出，请换一个分支（%s）", diagnosticOf(err))
	case strings.Contains(text, "already exists"):
		return conflictf(ErrConflict, "目标已存在，Git 拒绝创建（%s）", diagnosticOf(err))
	default:
		return err
	}
}

// gitFailureText is the lower-cased Git stderr, or the error text when the
// failure never reached Git.
func gitFailureText(err error) string {
	var gitErr *gitError
	if errors.As(err, &gitErr) {
		return strings.ToLower(gitErr.stderr)
	}
	return strings.ToLower(err.Error())
}

// diagnosticOf returns the Git explanation carried by err.
func diagnosticOf(err error) string {
	var gitErr *gitError
	if errors.As(err, &gitErr) {
		if text := diagnostic(gitErr.stderr); text != "" {
			return text
		}
	}
	return err.Error()
}

// Remove deletes one registered worktree. It never deletes the branch and never
// touches the main worktree.
func Remove(ctx context.Context, req RemoveRequest) error {
	info, err := resolveRepository(ctx, req.RepoPath)
	if err != nil {
		return err
	}
	target := strings.TrimSpace(req.Path)
	if target == "" {
		return invalidf("缺少 worktree 路径")
	}
	if !plainPath(target) {
		return invalidf("worktree 路径必须是绝对路径：%s", target)
	}
	target = filepath.Clean(target)
	entries, err := listWorktrees(ctx, info.root)
	if err != nil {
		return err
	}
	entry := findWorktree(entries, target)
	if entry == nil {
		return invalidf("该目录不是此仓库已登记的 worktree：%s", target)
	}
	if entry.IsMain {
		return conflictf(ErrMain, "%s 是主工作树，不能删除", entry.Path)
	}
	if entry.Locked && !req.Force {
		reason := entry.LockReason
		if reason == "" {
			reason = "Git 已锁定该登记"
		}
		return conflictf(ErrLocked, "%s 已锁定（%s），需显式强制删除", entry.Path, reason)
	}
	if entry.Prunable {
		if _, err := os.Stat(entry.Path); os.IsNotExist(err) {
			return pruneMissing(ctx, info.root, entry.Path)
		}
	}
	if !req.Force {
		status, err := (repository{dir: entry.Path}).text(ctx, readTimeout,
			"status", "--porcelain", "--untracked-files=normal")
		if err != nil {
			return conflictf(ErrConflict, "无法确认 worktree 状态，已保留现场：%s", entry.Path)
		}
		if status != "" {
			return conflictf(ErrDirty, "%s 含未提交的改动，需显式强制删除", entry.Path)
		}
	}
	args := []string{"worktree", "remove"}
	if req.Force {
		args = append(args, "--force", "--force")
	}
	if _, err := (repository{dir: info.root}).run(ctx, writeTimeout, append(args, "--", entry.Path)...); err != nil {
		return err
	}
	if _, err := os.Stat(entry.Path); err == nil {
		return conflictf(ErrConflict, "Git 未删除目录，仍保留现场：%s", entry.Path)
	}
	return nil
}

// findWorktree locates a registered entry. A directory that has already been
// deleted is matched lexically, but only while Git still marks it prunable.
func findWorktree(entries []Worktree, target string) *Worktree {
	for index := range entries {
		if pathidentity.SameExisting(entries[index].Path, target) {
			return &entries[index]
		}
	}
	for index := range entries {
		if entries[index].Prunable && pathidentity.SameNative(entries[index].Path, target) {
			return &entries[index]
		}
	}
	return nil
}

// pruneMissing drops the registration of a worktree whose directory is gone.
func pruneMissing(ctx context.Context, repoRoot, target string) error {
	if _, err := (repository{dir: repoRoot}).run(ctx, writeTimeout, "worktree", "prune", "--expire", "now"); err != nil {
		return err
	}
	entries, err := listWorktrees(ctx, repoRoot)
	if err != nil {
		return err
	}
	if findWorktree(entries, target) != nil {
		return conflictf(ErrConflict, "Git 未清理失效登记：%s", target)
	}
	return nil
}

// InspectWorktree reads one worktree directory's entry without reading the whole
// graph. It is used after Create so the caller gets the same shape as Inspect.
func InspectWorktree(ctx context.Context, dir string) (Worktree, error) {
	target := strings.TrimSpace(dir)
	if !plainPath(target) {
		return Worktree{}, invalidf("worktree 路径必须是绝对路径：%s", dir)
	}
	target = filepath.Clean(target)
	info, err := resolveRepository(ctx, target)
	if err != nil {
		return Worktree{}, err
	}
	entries, err := listWorktrees(ctx, info.root)
	if err != nil {
		return Worktree{}, err
	}
	entry := findWorktree(entries, target)
	if entry == nil {
		return Worktree{}, invalidf("该目录不是此仓库已登记的 worktree：%s", target)
	}
	single := []Worktree{*entry}
	fillStatus(ctx, single)
	return single[0], nil
}
