package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"agentrepo/internal/live"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitcheckpoint"
)

// maxSupplementCommandPath keeps a declared path below a bound a code host and a
// filesystem both accept.
const maxSupplementCommandPath = 4096

// materializeSupplements writes every declared Hub-stored worktree asset into
// the restored repository. It proves the digest before the file becomes visible,
// refuses to overwrite a tracked file, keeps the recorded executable bit, and
// never follows a link out of the root.
//
// A failure is fatal for the preparation: starting an Agent in a workspace that
// silently misses a declared dataset would look like a successful restore.
func materializeSupplements(ctx context.Context, download func(context.Context, string, string) error, root string, items []sessions.WorkspaceSupplement) error {
	if len(items) == 0 {
		return nil
	}
	if download == nil {
		return errors.New("Runner 缺少补充包下载能力")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("目标工作区不可用：%w", err)
	}
	rels := make([]string, 0, len(items))
	for _, item := range items {
		rel, err := supplementTargetPath(item)
		if err != nil {
			return err
		}
		rels = append(rels, rel)
	}
	tracked, err := gitcheckpoint.Tracked(ctx, resolvedRoot, rels)
	if err != nil {
		return fmt.Errorf("无法确认补充包目标是否被 Git 跟踪：%w", err)
	}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, _ := supplementTargetPath(item)
		if tracked[rel] {
			return fmt.Errorf("工作区补充包与已跟踪文件冲突：%s", rel)
		}
		if err := writeSupplement(ctx, download, resolvedRoot, rel, item); err != nil {
			return err
		}
	}
	return nil
}

// supplementTargetPath validates one declared path without touching the file
// system. Only a clean, relative, portable path is accepted.
func supplementTargetPath(item sessions.WorkspaceSupplement) (string, error) {
	rel := path.Clean(item.Path)
	if rel == "" || rel == "." || !filepath.IsLocal(filepath.FromSlash(rel)) ||
		len(rel) > maxSupplementCommandPath || strings.ContainsAny(rel, "\x00\\") ||
		rel != item.Path {
		return "", fmt.Errorf("工作区补充包路径无效：%q", item.Path)
	}
	if item.Size <= 0 || item.SHA256 == "" {
		return "", fmt.Errorf("工作区补充包声明不完整：%s", rel)
	}
	return rel, nil
}

// writeSupplement downloads one object next to its destination, proves the
// digest, then renames it into place. The destination and every parent below the
// root must stay inside the root and must not be a link.
func writeSupplement(ctx context.Context, download func(context.Context, string, string) error, root, rel string, item sessions.WorkspaceSupplement) error {
	target := filepath.Join(root, filepath.FromSlash(rel))
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	if !pathidentity.SameExisting(parent, resolvedParent) || !withinPath(root, resolvedParent) {
		return fmt.Errorf("工作区补充包路径越界：%s", rel)
	}
	if existing, err := os.Lstat(target); err == nil {
		if existing.Mode()&os.ModeSymlink != 0 || !existing.Mode().IsRegular() {
			return fmt.Errorf("工作区补充包目标不是普通文件：%s", rel)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	temp, err := os.CreateTemp(parent, ".supplement-*.partial")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tempPath)
		}
	}()
	if err := download(ctx, item.SHA256, tempPath); err != nil {
		return fmt.Errorf("补充包下载失败：%s：%w", rel, err)
	}
	digest, err := livesync.FileDigest(tempPath)
	if err != nil {
		return err
	}
	if digest != item.SHA256 {
		return fmt.Errorf("补充包摘要与声明不符：%s", rel)
	}
	if info, err := os.Stat(tempPath); err != nil || info.Size() != item.Size {
		return fmt.Errorf("补充包大小与声明不符：%s", rel)
	}
	mode := os.FileMode(0o644)
	if item.Mode&0o111 != 0 {
		mode = 0o755
	}
	if err := os.Chmod(tempPath, mode); err != nil {
		return err
	}
	if err := os.Rename(tempPath, target); err != nil {
		return err
	}
	committed = true
	return nil
}

// withinPath reports whether child is root or below it.
func withinPath(root, child string) bool {
	rel, err := filepath.Rel(root, child)
	if err != nil {
		return false
	}
	return rel == "." || filepath.IsLocal(rel)
}
