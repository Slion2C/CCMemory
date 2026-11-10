package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
	"github.com/coder/websocket"
)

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
	url, err := apiURL(c.HubURL, "/api/hub/executions/"+claim.SessionKey+"/relay")
	if err != nil {
		return err
	}
	url = "ws" + strings.TrimPrefix(url, "http")
	remote, res, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}})
	if err != nil {
		if res != nil && res.StatusCode == 409 {
			return sessions.ErrExecutionFenced
		}
		return err
	}
	defer remote.CloseNow()
	// Chat prompts are bounded after JSON decoding; escaping a 60 KiB prompt
	// (for example '<') can exceed the keyboard-frame bound on this trusted link.
	remote.SetReadLimit(wire.MaxServerFrame)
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
	var remoteWriteMu sync.Mutex
	writeRemote := func(wctx context.Context, kind websocket.MessageType, data []byte) error {
		remoteWriteMu.Lock()
		defer remoteWriteMu.Unlock()
		return remote.Write(wctx, kind, data)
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
				err = writeRemote(wctx, kind, data)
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
		// A demand frame or chat RPC is control, never terminal input. Forwarding it
		// would type the JSON into the Agent's prompt.
		if kind == websocket.MessageText {
			if active, ok := wire.DemandActive(data); ok {
				if gated {
					watched.Store(active)
				}
				continue
			}
			if wire.ControlType(data) == wire.FrameChatInput {
				var q wire.ChatInputFrame
				if json.Unmarshal(data, &q) != nil {
					return sessions.ErrExecutionFenced
				}
				reply := deliverChatInput(ctx, ep, claim.RunID, q)
				wctx, stop := context.WithTimeout(ctx, wire.WriteTimeout)
				err := writeRemote(wctx, websocket.MessageText, wire.Encode(reply))
				stop()
				if err != nil {
					return err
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
