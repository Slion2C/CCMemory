package hubclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// maxPromptAttachmentDownloadBytes mirrors the Hub's prompt-attachment upload
// cap. A Runner must never copy an unbounded response body into its workspace,
// even if a buggy or compromised Hub answers with more than any upload could
// contain.
const maxPromptAttachmentDownloadBytes = 10 << 20

// promptAttachmentURL builds the device download URL without escaping the path
// twice. The old code stored url.PathEscape output in u.Path, so URL.String
// escaped the '%' again (%2F became %252F) and the Hub resolved a different
// session key.
func promptAttachmentURL(rawBase, sessionKey, sha string) (string, error) {
	base, err := url.Parse(rawBase)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return "", fmt.Errorf("无效的 Hub 地址：%s", rawBase)
	}
	base.Path = "/api/hub/sessions/" + sessionKey + "/attachments/" + sha
	// RawPath is honored by URL.String only when it decodes back to Path, so the
	// request-target carries exactly one layer of escaping.
	base.RawPath = "/api/hub/sessions/" + url.PathEscape(sessionKey) + "/attachments/" + url.PathEscape(sha)
	base.RawQuery = ""
	base.Fragment = ""
	return base.String(), nil
}

// DownloadPromptAttachment fetches one Hub-held prompt image with the device
// token. The caller writes it to a Runner-local file.
func (c *ControlClient) DownloadPromptAttachment(ctx context.Context, token, sessionKey, sha string, w io.Writer) error {
	endpoint, err := promptAttachmentURL(c.HubURL, sessionKey, sha)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := hubHTTP(&http.Client{Timeout: 30 * time.Second})
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		if len(raw) == 0 {
			return fmt.Errorf("下载图片失败（HTTP %d）", res.StatusCode)
		}
		return errors.New(string(raw))
	}
	if res.ContentLength > maxPromptAttachmentDownloadBytes {
		return fmt.Errorf("下载图片失败：响应超过 %d MiB 上限", maxPromptAttachmentDownloadBytes>>20)
	}
	if _, err := io.Copy(w, io.LimitReader(res.Body, maxPromptAttachmentDownloadBytes)); err != nil {
		return err
	}
	// A body of unknown length is bounded by the probe: one extra byte means the
	// Hub sent more than any legitimate upload.
	var probe [1]byte
	if count, _ := res.Body.Read(probe[:]); count > 0 {
		return fmt.Errorf("下载图片失败：响应超过 %d MiB 上限", maxPromptAttachmentDownloadBytes>>20)
	}
	return nil
}
