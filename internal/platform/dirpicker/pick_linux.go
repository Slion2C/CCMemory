//go:build linux

package dirpicker

import (
	"context"
	"errors"
	"os/exec"
	"strings"
)

// Pick opens the first available native folder chooser. An empty path means the
// user canceled.
func Pick(ctx context.Context) (string, error) {
	candidates := []struct {
		name string
		args []string
	}{
		{"zenity", []string{"--file-selection", "--directory", "--title=选择会话工作目录"}},
		{"kdialog", []string{"--getexistingdirectory"}},
	}
	for _, candidate := range candidates {
		path, err := exec.LookPath(candidate.name)
		if err != nil {
			continue
		}
		output, err := exec.CommandContext(ctx, path, candidate.args...).Output()
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			var exit *exec.ExitError
			// zenity and kdialog both exit 1 when the dialog is canceled.
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				return "", nil
			}
			continue
		}
		return strings.TrimSpace(string(output)), nil
	}
	return "", ErrUnsupported
}
