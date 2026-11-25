// Package gitworktree manages ordinary local Git worktrees for Local mode: it
// lists the worktrees and commits of one repository, creates a linked worktree
// from an explicit start point, and removes one again.
//
// It is a Local-mode capability, not a Runner checkpoint path. It never fetches,
// pushes or touches a remote, never deletes a branch, never moves a worktree and
// never rewrites the user's index or working bytes of another worktree. Every
// read uses only Git plumbing that cannot refresh the index, run an external
// diff driver or prompt for credentials.
package gitworktree
