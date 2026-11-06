//go:build !windows

package checkpointengine

import "os/exec"

func hideRestoreCommand(cmd *exec.Cmd) {}
