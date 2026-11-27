package hubclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"agentrepo/internal/devices"
	hubwire "agentrepo/internal/protocol/hub"
	"agentrepo/internal/runner"

	"github.com/coder/websocket"
)

// ControlClient is the Runner's Hub control-plane client. The snapshot cache
// keeps the last successful state transfer so a conditional request can be
// answered with 304 and no body while its Runner idles.
type ControlClient struct {
	HubURL string

	snapshotMu    sync.Mutex
	snapshotToken [sha256.Size]byte
	snapshotETag  string
	snapshotRaw   []byte
}

var controlClient = &http.Client{Timeout: 15 * time.Second}

func (c *ControlClient) Pair(ctx context.Context, input devices.PairInput) (string, error) {
	body, err := json.Marshal(hubwire.PairRequest(input))
	if err != nil {
		return "", err
	}
	endpoint, err := apiURL(c.HubURL, "/api/hub/devices/pair")
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hubHTTP(controlClient).Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode == http.StatusUnauthorized {
		return "", runner.ErrUnauthorized
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("配对失败（HTTP %d）", res.StatusCode)
	}
	var out struct {
		DeviceToken string `json:"deviceToken"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.DeviceToken == "" {
		return "", errors.New("配对响应无效")
	}
	return out.DeviceToken, nil
}
func (c *ControlClient) Connect(ctx context.Context, token string) (runner.Control, error) {
	endpoint, err := wsURL(c.HubURL)
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	conn, resp, err := websocket.Dial(ctx, endpoint, hubWebSocket(&websocket.DialOptions{HTTPHeader: header}))
	if err != nil {
		if resp != nil && resp.Body != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return nil, runner.ErrUnauthorized
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	// Keep cancellation active through Close: a peer may never read its close frame.
	stop := context.AfterFunc(ctx, func() { _ = conn.CloseNow() })
	return &control{conn: conn, stop: stop}, nil
}

func apiURL(raw, path string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("无效的 Hub 地址：%s", raw)
	}
	u.Path = path
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}
func wsURL(raw string) (string, error) {
	endpoint, err := apiURL(raw, "/api/hub/runner/ws")
	if err != nil {
		return "", err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	default:
		u.Scheme = "ws"
	}
	return u.String(), nil
}

type control struct {
	conn *websocket.Conn
	stop func() bool
	mu   sync.Mutex
}

func (c *control) Send(ctx context.Context, p devices.Presence) error {
	raw, err := json.Marshal(hubwire.RunnerFrame(p))
	if err != nil {
		return err
	}
	// Step feedback and attachment results can originate on different
	// goroutines; coder/websocket permits only one concurrent writer.
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.Write(ctx, websocket.MessageText, raw)
}
func (c *control) Receive(ctx context.Context) (devices.Presence, error) {
	_, data, err := c.conn.Read(ctx)
	if err != nil {
		return devices.Presence{}, err
	}
	var frame hubwire.RunnerFrame
	_ = json.Unmarshal(data, &frame)
	return devices.Presence(frame), nil
}
func (c *control) Close() error {
	defer c.stop()
	// Shutdown must not wait for a peer to acknowledge a close frame.
	return c.conn.CloseNow()
}

var _ runner.Transport = (*ControlClient)(nil)
