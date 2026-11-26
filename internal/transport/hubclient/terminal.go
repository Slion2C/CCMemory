package hubclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
	"github.com/coder/websocket"
)

// relayDialURL builds the relay WebSocket URL. A native session key may contain
// slashes, so it must travel as one escaped path segment; appending the escaped
// segment to the apiURL-built base keeps %2F from being escaped a second time
// (which apiURL would do because it replaces the whole path).
func relayDialURL(hubURL, sessionKey string) (string, error) {
	base, err := apiURL(hubURL, "/api/hub/executions")
	if err != nil {
		return "", err
	}
	endpoint := base + "/" + url.PathEscape(sessionKey) + "/relay"
	return "ws" + strings.TrimPrefix(endpoint, "http"), nil
}

// Relay opens outbound connections only. The worker token never leaves this
// device; the Hub authenticates the device and verifies the bound RunClaim.
func (c *ControlClient) Relay(ctx context.Context, token string, claim sessions.RunClaim, endpoint func() (terminal.WorkerEndpoint, error)) error {
	for ctx.Err() == nil {
		ep, err := endpoint()
		if err != nil {
			return err
		}
		// Refusal can be temporary (stopping followed by a failed Git recheck).
		// Keep retrying while this supervisor still owns a live local endpoint.
		_ = c.relayOnce(ctx, token, claim, ep)
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return ctx.Err()
}
func (c *ControlClient) relayOnce(ctx context.Context, token string, claim sessions.RunClaim, ep terminal.WorkerEndpoint) error {
	url, err := relayDialURL(c.HubURL, claim.SessionKey)
	if err != nil {
		return err
	}
	remote, res, err := websocket.Dial(ctx, url, hubWebSocket(&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}}))
	if err != nil {
		// A failed handshake can still carry a response; release it so a refused
		// relay retry does not leak connection bodies.
		if res != nil && res.Body != nil {
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
		}
		if res != nil && res.StatusCode == 409 {
			return sessions.ErrExecutionFenced
		}
		return err
	}
	defer remote.CloseNow()
	remote.SetReadLimit(wire.MaxClientFrame)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { remote.CloseNow() })
	defer stop()
	raw, _ := json.Marshal(claim)
	if err = remote.Write(ctx, websocket.MessageText, raw); err != nil {
		return err
	}
	readyCtx, done := context.WithTimeout(ctx, 5*time.Second)
	_, ready, err := remote.Read(readyCtx)
	done()
	if err != nil {
		return err
	}
	// A Hub that asks for demand gating gets it. An older Hub sends a plain
	// ready frame, and this Runner keeps streaming exactly as before.
	gated := false
	var watched atomic.Bool
	if frame, ok := wire.RelayReady(ready); ok && frame.Demand {
		gated = true
		watched.Store(frame.Active)
	}
	worker, _, err := websocket.Dial(ctx, "ws://"+ep.Address+"/terminal", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + ep.Token}}})
	if err != nil {
		return err
	}
	defer worker.CloseNow()
	worker.SetReadLimit(wire.MaxServerFrame)
	stopWorker := context.AfterFunc(ctx, func() { worker.CloseNow() })
	defer stopWorker()
	if err = worker.Write(ctx, websocket.MessageText, []byte(`{"type":"mode","writable":true}`)); err != nil {
		return err
	}
	doneCopy := make(chan error, 1)
	go func() {
		for {
			kind, data, err := worker.Read(ctx)
			if err == nil {
				// The worker still has to be drained while nobody watches, or the
				// Agent's PTY would block. Only the network hop is skipped.
				if kind == websocket.MessageBinary && gated && !watched.Load() {
					continue
				}
				wctx, stop := context.WithTimeout(ctx, wire.WriteTimeout)
				err = remote.Write(wctx, kind, data)
				stop()
			}
			if err != nil {
				doneCopy <- err
				cancel()
				return
			}
		}
	}()
	defer func() { cancel(); <-doneCopy }()
	for {
		kind, data, err := remote.Read(ctx)
		if err != nil {
			return err
		}
		// A demand frame is control, never terminal input. Forwarding it would
		// type the JSON into the Agent's prompt.
		if kind == websocket.MessageText {
			if active, ok := wire.DemandActive(data); ok {
				if gated {
					watched.Store(active)
				}
				continue
			}
		}
		wctx, stop := context.WithTimeout(ctx, wire.WriteTimeout)
		err = worker.Write(wctx, kind, data)
		stop()
		if err != nil {
			return err
		}
	}
}
