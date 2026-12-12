package runnerengine

import (
	"os"
	"path/filepath"

	"agentrepo/internal/platform/safefs"
)

// freshManagedRestorePath returns a new, empty managed workspace when a
// directory-snapshot restore would land in a non-empty AgentRepo-managed
// directory. The old directory keeps its files; the run binds the fresh path and
// the snapshot is unpacked there. A user-selected directory outside
// <data>/runner/workspaces is never redirected: it keeps the fail-closed
// "choose a new workspace" answer.
func freshManagedRestorePath(dataDir, lineageID, runID, cwd string) (string, bool) {
	if dataDir == "" || cwd == "" {
		return cwd, false
	}
	managed := filepath.Join(dataDir, "runner", "workspaces")
	if !safefs.WithinOrEqual(managed, cwd) {
		return cwd, false
	}
	entries, err := os.ReadDir(cwd)
	if err != nil || len(entries) == 0 {
		return cwd, false
	}
	fresh := filepath.Join(managed, ManagedDirectoryKey(lineageID+"\x00"+runID))
	if fresh == filepath.Clean(cwd) {
		return cwd, false
	}
	return fresh, true
}
