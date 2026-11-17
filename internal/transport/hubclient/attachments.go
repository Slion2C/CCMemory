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

// downloadPromptAttachment fetches one Hub-held prompt image with the device
// token. The caller writes it to a Runner-local file.
func (c *ControlClient) DownloadPromptAttachment(ctx context.Context, token, sessionKey, sha string, w io.Writer) error {
	endpoint, err := apiURL(c.HubURL, "/api/hub/sessions/"+url.PathEscape(sessionKey)+"/attachments/"+url.PathEscape(sha))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second}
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
	_, err = io.Copy(w, res.Body)
	return err
}
