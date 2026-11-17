package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"agentrepo/internal/devices"
)

var promptDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type promptAttachmentDownloader interface {
	DownloadPromptAttachment(context.Context, string, string, string, io.Writer) error
}

// handlePromptAttachment materializes one Hub prompt image in the active
// workspace. It never accepts a target path from the Hub outside that
// workspace, and it verifies the content hash before publishing the file.
func (c *Client) handlePromptAttachment(ctx context.Context, token string, request devices.PromptAttachment) devices.PromptAttachment {
	result := devices.PromptAttachment{RequestID: request.RequestID}
	fail := func(err error) devices.PromptAttachment {
		result.Error = err.Error()
		return result
	}
	if !promptDigest.MatchString(request.SHA256) {
		return fail(errors.New("附件哈希无效"))
	}
	workspace, err := filepath.Abs(strings.TrimSpace(request.WorkspacePath))
	if err != nil || workspace == "" {
		return fail(errors.New("会话工作区无效"))
	}
	if info, err := os.Stat(workspace); err != nil || !info.IsDir() {
		return fail(errors.New("会话工作区不存在"))
	}
	name := filepath.Base(strings.TrimSpace(request.Name))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"|?*`, r) {
			return '-'
		}
		return r
	}, name)
	name = strings.TrimRight(name, ". ")
	if name == "." || name == "" || strings.ContainsAny(name, "\x00\r\n/\\") {
		return fail(errors.New("附件文件名无效"))
	}
	if len(name) > 96 {
		name = name[:96]
	}
	dir := filepath.Join(workspace, ".agentrepo", "attachments")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(err)
	}
	targetName := request.SHA256[:12] + "-" + name
	target := filepath.Join(dir, targetName)
	rel, err := filepath.Rel(workspace, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fail(errors.New("附件路径越界"))
	}
	if existing, err := os.Open(target); err == nil {
		hasher := sha256.New()
		_, copyErr := io.Copy(hasher, existing)
		_ = existing.Close()
		if copyErr == nil && hex.EncodeToString(hasher.Sum(nil)) == request.SHA256 {
			result.Path = target
			return result
		}
	}
	downloader, ok := c.Transport.(promptAttachmentDownloader)
	if !ok {
		return fail(errors.New("Runner 不支持下载对话图片"))
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return fail(err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	hasher := sha256.New()
	if err := downloader.DownloadPromptAttachment(ctx, token, request.SessionKey, request.SHA256, io.MultiWriter(tmp, hasher)); err != nil {
		_ = tmp.Close()
		return fail(fmt.Errorf("下载图片失败：%w", err))
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	if hex.EncodeToString(hasher.Sum(nil)) != request.SHA256 {
		return fail(errors.New("图片哈希校验失败"))
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fail(err)
	}
	result.Path = target
	return result
}
