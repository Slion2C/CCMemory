package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"

	"agentrepo/internal/model"
)

// ErrUnauthorized means the hub rejected the pairing code or the device token.
// The client stops reconnecting; a revoked device must not keep trying.
var ErrUnauthorized = errors.New("Hub 拒绝了设备凭据")

// Client pairs once and then keeps a control websocket open.
type Client struct {
	HubURL          string
	DataDir         string
	PairToken       string
	DeviceName      string
	CodexBin        string
	ClaudeBin       string
	Heartbeat       time.Duration
	CodexHome       string
	ClaudeHome      string
	RefreshInterval time.Duration
}

var controlClient = &http.Client{Timeout: 15 * time.Second}

// Run blocks until ctx is cancelled or the hub rejects the device credentials.
func (c *Client) Run(ctx context.Context, onReady func()) error {
	if c.Heartbeat <= 0 {
		c.Heartbeat = 15 * time.Second
	}
	if c.RefreshInterval <= 0 {
		c.RefreshInterval = 5 * time.Second
	}
	var once bool
	ready := func() {
		if once || onReady == nil {
			return
		}
		once = true
		onReady()
	}
	id, runtimeID, err := LoadOrCreate(c.DataDir)
	if err != nil {
		return err
	}
	backoff := 200 * time.Millisecond
	syncer := newWorkspaceSync(c, id.DeviceID)
	for {
		err := c.session(ctx, &id, runtimeID, ready, syncer)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrUnauthorized) || err == nil {
			return err
		}
		log.Printf("Runner 连接失败：%v；%s 后重试", err, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if backoff < time.Second {
			backoff *= 2
		}
	}
}

func (c *Client) session(ctx context.Context, id *Identity, runtimeID string, onReady func(), syncer *workspaceSync) error {
	if err := c.ensureToken(ctx, id, runtimeID); err != nil {
		return err
	}
	err := c.stream(ctx, *id, runtimeID, onReady, syncer)
	if !errors.Is(err, ErrUnauthorized) || c.PairToken == "" {
		return err
	}
	// The saved token was revoked. A new pairing code may replace it while
	// the stable device id stays on disk.
	syncer.resetHistory()
	id.Token = ""
	if err := c.ensureToken(ctx, id, runtimeID); err != nil {
		return err
	}
	return c.stream(ctx, *id, runtimeID, onReady, syncer)
}

func (c *Client) ensureToken(ctx context.Context, id *Identity, runtimeID string) error {
	changed := false
	if c.DeviceName != "" && id.Name != c.DeviceName {
		id.Name = c.DeviceName
		changed = true
	}
	if id.Token == "" {
		if c.PairToken == "" {
			return errors.New("缺少设备凭据")
		}
		token, err := c.pair(ctx, *id, runtimeID)
		if err != nil {
			return err
		}
		id.Token = token
		changed = true
	}
	if changed {
		if err := Save(c.DataDir, *id); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) pair(ctx context.Context, id Identity, runtimeID string) (string, error) {
	snap := Probe(c.CodexBin, c.ClaudeBin)
	body, err := json.Marshal(model.PairRequest{
		Token:        c.PairToken,
		DeviceID:     id.DeviceID,
		RuntimeID:    runtimeID,
		Name:         id.Name,
		OS:           snap.OS,
		Arch:         snap.Arch,
		Hostname:     snap.Hostname,
		Capabilities: snap.Capabilities,
	})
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
	res, err := controlClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode == http.StatusUnauthorized {
		return "", ErrUnauthorized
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

func (c *Client) stream(ctx context.Context, id Identity, runtimeID string, onReady func(), syncer *workspaceSync) error {
	endpoint, err := wsURL(c.HubURL)
	if err != nil {
		return err
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+id.Token)
	conn, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		if resp != nil && resp.Body != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return ErrUnauthorized
		}
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer func() { _ = conn.CloseNow() }()

	snap := Probe(c.CodexBin, c.ClaudeBin)
	hello, err := json.Marshal(model.RunnerFrame{
		Type:         "hello",
		DeviceID:     id.DeviceID,
		RuntimeID:    runtimeID,
		OS:           snap.OS,
		Arch:         snap.Arch,
		Hostname:     snap.Hostname,
		Capabilities: snap.Capabilities,
	})
	if err != nil {
		return err
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	ackCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, ackData, err := conn.Read(ackCtx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	var helloAck model.RunnerFrame
	if json.Unmarshal(ackData, &helloAck) == nil && helloAck.Type == "hello_ack" {
		syncer.seedHistory(helloAck.HistoryCursors)
	}
	if err := syncer.send(ctx, conn, true); err != nil {
		return err
	}
	onReady()

	errCh := make(chan error, 1)
	refreshCh := make(chan struct{}, 1)
	historyAckCh := make(chan historyAck, 8)
	readCtx, stopRead := context.WithCancel(ctx)
	defer stopRead()
	go func() {
		for {
			_, data, err := conn.Read(readCtx)
			if err != nil {
				errCh <- err
				return
			}
			var frame model.RunnerFrame
			if json.Unmarshal(data, &frame) == nil {
				switch frame.Type {
				case "refresh":
					select {
					case refreshCh <- struct{}{}:
					default:
					}
				case "history_ack":
					select {
					case historyAckCh <- historyAck{sessionKey: frame.SessionKey, offset: frame.CommittedOffset, records: frame.SyncedRecords}:
					default:
					}
				case "error":
					if frame.Error == "" {
						frame.Error = "Hub 拒绝了历史批次"
					}
					log.Printf("历史同步错误（会话 %s）：%s", frame.SessionKey, frame.Error)
					historyAckCh <- historyAck{sessionKey: frame.SessionKey, err: fmt.Errorf("Hub 拒绝历史批次：%s", frame.Error)}
				}
			}
		}
	}()
	if err := syncer.sendHistory(ctx, conn, historyAckCh); err != nil {
		return err
	}
	ticker := time.NewTicker(c.Heartbeat)
	defer ticker.Stop()
	scanTicker := time.NewTicker(c.RefreshInterval)
	defer scanTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errCh:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case <-scanTicker.C:
			if err := syncer.send(ctx, conn, false); err != nil {
				return err
			}
			if err := syncer.sendHistory(ctx, conn, historyAckCh); err != nil {
				return err
			}
		case <-refreshCh:
			if err := syncer.send(ctx, conn, true); err != nil {
				return err
			}
			if err := syncer.sendHistory(ctx, conn, historyAckCh); err != nil {
				return err
			}
		case <-ticker.C:
			beat, err := json.Marshal(model.RunnerFrame{Type: "heartbeat", RuntimeID: runtimeID})
			if err != nil {
				return err
			}
			if err := conn.Write(ctx, websocket.MessageText, beat); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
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
