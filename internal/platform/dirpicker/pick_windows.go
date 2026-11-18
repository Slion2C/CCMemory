//go:build windows

package dirpicker

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// pickScript uses Windows PowerShell (STA) because FolderBrowserDialog needs a
// single-threaded apartment. Output is forced to UTF-8 so Chinese paths survive
// the redirected stdout encoding.
const pickScript = `[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false
Add-Type -AssemblyName System.Windows.Forms | Out-Null
$dialog = New-Object System.Windows.Forms.FolderBrowserDialog
$dialog.Description = '选择会话工作目录'
$dialog.ShowNewFolderButton = $true
if ($dialog.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) {
  [Console]::Out.Write($dialog.SelectedPath)
}
`

// Pick opens the native folder chooser. An empty path means the user canceled.
func Pick(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "powershell.exe",
		"-NoProfile", "-STA", "-WindowStyle", "Hidden", "-Command", pickScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			return "", fmt.Errorf("无法打开目录选择器：%w", err)
		}
		return "", fmt.Errorf("无法打开目录选择器：%s", detail)
	}
	return strings.TrimSpace(string(output)), nil
}
