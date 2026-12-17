//go:build !windows

package runner

import "os/exec"

func hideWorkspaceInitCommand(*exec.Cmd) {}
