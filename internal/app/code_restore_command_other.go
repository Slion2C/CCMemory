//go:build !windows

package app

import "os/exec"

func hideRestoreCommand(cmd *exec.Cmd) {}
