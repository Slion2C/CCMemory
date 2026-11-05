//go:build !windows

package codecheckpoint

import "os/exec"

func hideGitCommand(cmd *exec.Cmd) {}
