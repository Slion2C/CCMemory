package runnerengine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/terminal"
)

// writeManagedPathNote records the source→target working-directory mapping in a
// managed Agent home. The terminal worker reads this sidecar at launch and
// hook-capable Agents (Claude today) return it as SessionStart context, so a
// cross-Runner restore explains where the historical absolute paths point
// without rewriting a byte of native history.
//
// It only writes inside <data>/runner/homes: an imported session may share the
// user's real home, and that home must never be touched. An empty source (the
// session now resumes in its original path) removes a stale note.
func writeManagedPathNote(dataDir, home, sourceCWD, targetCWD string) error {
	if home == "" || dataDir == "" {
		return nil
	}
	managed := filepath.Join(dataDir, "runner", "homes")
	rel, err := filepath.Rel(managed, home)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	file := filepath.Join(home, terminal.PathNoteFileName)
	note := managedPathNote(sourceCWD, targetCWD)
	if note == "" {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return atomicfile.Write(file, []byte(note))
}

// managedPathNote is empty when the two paths refer to the same tree: there is
// nothing to explain and a stale note from an earlier move must not survive.
func managedPathNote(sourceCWD, targetCWD string) string {
	sourceCWD = strings.TrimSpace(sourceCWD)
	targetCWD = strings.TrimSpace(targetCWD)
	if sourceCWD == "" || targetCWD == "" ||
		pathidentity.SameNative(sourceCWD, targetCWD) {
		return ""
	}
	return fmt.Sprintf(
		"这个会话由 AgentRepo 从另一个 Runner 或工作目录恢复。\n"+
			"源工作目录：%s\n当前工作目录：%s\n"+
			"历史消息中的源绝对路径可能已不存在；请以当前工作目录为准。\n",
		sourceCWD, targetCWD)
}
