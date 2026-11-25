package gitworktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"agentrepo/internal/platform/pathidentity"
)

const (
	// DefaultCommitLimit is the number of graph commits read when the caller
	// names no limit.
	DefaultCommitLimit = 60
	// MaxCommitLimit caps one graph read so a huge repository cannot stall the
	// Local UI or serialize an unbounded JSON payload.
	MaxCommitLimit = 150

	commitFormat = "%H%x1f%h%x1f%P%x1f%s%x1f%ct%x1f%D"
)

// NormalizeLimit clamps a requested commit count into the supported window.
func NormalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultCommitLimit
	}
	if limit > MaxCommitLimit {
		return MaxCommitLimit
	}
	return limit
}

// Inspect reads one repository: its worktrees, local branches and recent
// commits. A directory that is not inside a Git worktree is ErrNotGitRepo.
func Inspect(ctx context.Context, dir string, limit int) (Snapshot, error) {
	info, err := resolveRepository(ctx, dir)
	if err != nil {
		return Snapshot{}, err
	}
	entries, err := listWorktrees(ctx, info.root)
	if err != nil {
		return Snapshot{}, err
	}
	fillStatus(ctx, entries)
	mainRoot := info.root
	if len(entries) > 0 {
		mainRoot = entries[0].Path
	}
	branches, err := readBranches(ctx, info.root)
	if err != nil {
		return Snapshot{}, err
	}
	branchSet := make(map[string]bool, len(branches))
	for _, name := range branches {
		branchSet[name] = true
	}
	current := ""
	if out, err := (repository{dir: info.root}).text(ctx, readTimeout, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && out != "HEAD" {
		current = out
	}
	heads := map[string][]string{}
	for _, entry := range entries {
		if entry.Head == "" || entry.Bare {
			continue
		}
		heads[entry.Head] = append(heads[entry.Head], entry.Path)
	}
	commits, err := readCommits(ctx, info.root, branchSet, heads, NormalizeLimit(limit), detachedHeads(entries))
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		RepositoryRoot: info.root,
		MainRoot:       mainRoot,
		RepoName:       filepath.Base(mainRoot),
		DefaultParent:  DefaultParent(mainRoot),
		CurrentBranch:  current,
		Worktrees:      entries,
		Branches:       branches,
		Commits:        commits,
	}, nil
}

// detachedHeads returns the HEAD commits of detached worktrees, so a graph read
// still shows a commit that no branch points at.
func detachedHeads(entries []Worktree) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Detached && entry.Head != "" && !entry.Bare {
			out = append(out, entry.Head)
		}
	}
	return out
}

// resolveRepository resolves any directory inside a repository to its worktree
// top level and shared Git directory.
func resolveRepository(ctx context.Context, dir string) (repoInfo, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return repoInfo{}, invalidf("请先选择仓库目录")
	}
	if !filepath.IsAbs(dir) {
		return repoInfo{}, invalidf("仓库路径必须是绝对路径：%s", dir)
	}
	dir = filepath.Clean(dir)
	stat, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return repoInfo{}, &codedError{kind: ErrNotGitRepo, message: fmt.Sprintf("仓库目录不存在：%s", dir)}
		}
		return repoInfo{}, &codedError{kind: ErrNotGitRepo, message: fmt.Sprintf("无法访问仓库目录：%s", dir)}
	}
	if !stat.IsDir() {
		return repoInfo{}, &codedError{kind: ErrNotGitRepo, message: fmt.Sprintf("不是目录：%s", dir)}
	}
	r := repository{dir: dir}
	root, err := r.text(ctx, readTimeout, "rev-parse", "--show-toplevel")
	if err != nil || root == "" {
		return repoInfo{}, &codedError{kind: ErrNotGitRepo, message: fmt.Sprintf("该目录不是 Git 仓库：%s", dir)}
	}
	info := repoInfo{root: filepath.Clean(root)}
	if out, err := (repository{dir: info.root}).text(ctx, readTimeout, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
		info.commonDir = filepath.Clean(out)
	}
	return info, nil
}

// listWorktrees parses `git worktree list --porcelain -z`. The primary worktree
// is always the first record and is marked IsMain.
func listWorktrees(ctx context.Context, repoRoot string) ([]Worktree, error) {
	out, err := (repository{dir: repoRoot}).run(ctx, readTimeout, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	entries := []Worktree{}
	var current *Worktree
	for _, field := range strings.Split(out, "\x00") {
		field = strings.TrimSuffix(field, "\n")
		switch {
		case field == "":
			continue
		case strings.HasPrefix(field, "worktree "):
			entries = append(entries, Worktree{Path: strings.TrimPrefix(field, "worktree ")})
			current = &entries[len(entries)-1]
			continue
		case current == nil:
			continue
		}
		switch {
		case field == "bare":
			current.Bare = true
		case field == "detached":
			current.Detached = true
		case field == "locked":
			current.Locked = true
		case strings.HasPrefix(field, "locked "):
			current.Locked = true
			current.LockReason = strings.TrimPrefix(field, "locked ")
		case strings.HasPrefix(field, "HEAD "):
			current.Head = strings.TrimPrefix(field, "HEAD ")
		case strings.HasPrefix(field, "branch "):
			current.Branch = strings.TrimPrefix(strings.TrimPrefix(field, "branch "), "refs/heads/")
		case field == "prunable":
			current.Prunable = true
		case strings.HasPrefix(field, "prunable "):
			current.Prunable = true
			current.PruneReason = strings.TrimPrefix(field, "prunable ")
		}
	}
	if len(entries) > 0 {
		entries[0].IsMain = true
	}
	for index := range entries {
		entries[index].Path = pathidentity.NormalizeNative(entries[index].Path)
	}
	return entries, nil
}

// fillStatus marks whether each existing worktree has uncommitted content. A
// missing directory keeps StatusKnown false and is usually prunable instead.
func fillStatus(ctx context.Context, entries []Worktree) {
	for index := range entries {
		entry := &entries[index]
		if entry.Bare {
			continue
		}
		if _, err := os.Stat(entry.Path); err != nil {
			continue
		}
		status, err := (repository{dir: entry.Path}).text(ctx, readTimeout,
			"status", "--porcelain", "--untracked-files=normal")
		if err != nil {
			continue
		}
		entry.StatusKnown = true
		entry.Dirty = status != ""
	}
}

// readBranches lists local branches in stable order.
func readBranches(ctx context.Context, repoRoot string) ([]string, error) {
	out, err := (repository{dir: repoRoot}).text(ctx, readTimeout,
		"for-each-ref", "--format=%(refname:short)", "refs/heads")
	if err != nil {
		return nil, err
	}
	branches := []string{}
	for _, line := range strings.Split(out, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			branches = append(branches, name)
		}
	}
	sort.Strings(branches)
	return branches, nil
}

// readCommits reads the newest `limit` commits reachable from every ref plus the
// given extra start points (detached worktree heads).
func readCommits(ctx context.Context, repoRoot string, branches map[string]bool, heads map[string][]string, limit int, extra []string) ([]Commit, error) {
	args := []string{
		"log",
		"--topo-order",
		"--max-count=" + strconv.Itoa(limit),
		"-z",
		"--format=" + commitFormat,
		"--all",
	}
	for _, start := range extra {
		if validObjectID(start) {
			args = append(args, start)
		}
	}
	out, err := (repository{dir: repoRoot}).run(ctx, readTimeout, args...)
	if err != nil {
		// A repository without any commit has nothing to draw; that is not an
		// error the UI has to surface as a failure.
		if isEmptyHistory(ctx, repoRoot) {
			return []Commit{}, nil
		}
		return nil, err
	}
	commits := []Commit{}
	for _, record := range strings.Split(out, "\x00") {
		record = strings.TrimSpace(record)
		if record == "" {
			continue
		}
		fields := strings.Split(record, "\x1f")
		if len(fields) < 6 {
			continue
		}
		sha := strings.TrimSpace(fields[0])
		if sha == "" {
			continue
		}
		commit := Commit{
			SHA:       sha,
			Short:     strings.TrimSpace(fields[1]),
			Parents:   strings.Fields(fields[2]),
			Summary:   strings.TrimSpace(fields[3]),
			Refs:      parseDecorations(fields[5], branches),
			Worktrees: append([]string{}, heads[sha]...),
		}
		if seconds, err := strconv.ParseInt(strings.TrimSpace(fields[4]), 10, 64); err == nil {
			commit.Date = time.Unix(seconds, 0).UTC()
		}
		if commit.Parents == nil {
			commit.Parents = []string{}
		}
		commits = append(commits, commit)
	}
	return commits, nil
}

// isEmptyHistory reports whether the repository has no commit at all.
func isEmptyHistory(ctx context.Context, repoRoot string) bool {
	_, err := (repository{dir: repoRoot}).text(ctx, readTimeout, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	return err != nil
}

// parseDecorations turns `%D` into typed refs. Remote-tracking names are
// dropped: the Local graph only shows HEAD, local branches and tags.
func parseDecorations(raw string, branches map[string]bool) []CommitRef {
	refs := []CommitRef{}
	seen := map[string]bool{}
	add := func(kind CommitRefKind, name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		key := string(kind) + "\x00" + name
		if seen[key] {
			return
		}
		seen[key] = true
		refs = append(refs, CommitRef{Kind: kind, Name: name})
	}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		switch {
		case item == "":
		case item == "HEAD":
			add(RefHead, "HEAD")
		case strings.HasPrefix(item, "HEAD -> "):
			add(RefHead, "HEAD")
			add(RefBranch, strings.TrimPrefix(item, "HEAD -> "))
		case strings.Contains(item, " -> "):
			// A remote HEAD symref such as origin/HEAD -> origin/main.
		case strings.HasPrefix(item, "tag: "):
			add(RefTag, strings.TrimPrefix(item, "tag: "))
		case branches[item]:
			add(RefBranch, item)
		}
	}
	return refs
}

// validObjectID reports whether value looks like a full or abbreviated object
// name. It keeps a detached HEAD from being pasted into an argument position
// when it is anything other than hex.
func validObjectID(value string) bool {
	if len(value) < 4 || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}
