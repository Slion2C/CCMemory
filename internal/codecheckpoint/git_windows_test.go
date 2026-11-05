//go:build windows

package codecheckpoint

import (
	"context"
	"testing"
)

func TestGitCommandAlwaysHidesWindow(t *testing.T) {
	cmd, err := gitCommand(context.Background(), gitOptions{}, "--version")
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow || cmd.SysProcAttr.CreationFlags&0x08000000 == 0 {
		t.Fatal("Git command must hide console windows")
	}
}
