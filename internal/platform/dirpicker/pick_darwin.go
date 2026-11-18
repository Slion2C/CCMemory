//go:build darwin

package dirpicker

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

const pickScript = `POSIX path of (choose folder with prompt "选择会话工作目录")`

// Pick opens the native folder chooser. An empty path means the user canceled.
func Pick(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, "osascript", "-e", pickScript).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		detail := string(output)
		if strings.Contains(detail, "User canceled") || strings.Contains(detail, "(-128)") {
			return "", nil
		}
		return "", fmt.Errorf("无法打开目录选择器：%s", strings.TrimSpace(detail))
	}
	return strings.TrimSpace(string(output)), nil
}
