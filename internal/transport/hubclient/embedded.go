package hubclient

import (
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// A Runner process talks to exactly one Hub, so the embedded-node transport is
// installed once at startup instead of threaded through every constructor.
// Loopback worker paths (local terminal worker, prompt attachment staging) never
// use these helpers and keep dialing the system stack directly.
var embeddedClient atomic.Pointer[http.Client]

// defaultEmbeddedTimeout bounds a Hub request whose caller did not choose a
// timeout. The embedded node's HTTPClient reports Timeout 0, so handing it to a
// control request silently discarded the 15s/30s limits the Runner depends on:
// a half-open tailnet path could hang the protocol snapshot forever.
const defaultEmbeddedTimeout = 30 * time.Second

// UseEmbeddedTransport routes every Hub request through the given client, whose
// dials go through the embedded Tailscale node. Passing nil restores the default
// HTTP transport.
func UseEmbeddedTransport(client *http.Client) {
	if client == nil {
		embeddedClient.Store(nil)
		return
	}
	embeddedClient.Store(client)
}

// hubHTTP returns the client for Hub traffic. In embedded-tailnet mode every
// call gets a client that shares the node's Transport but inherits the caller's
// timeout, so a request still fails within the caller's bound instead of
// Timeout 0. Callers without a timeout get defaultEmbeddedTimeout, except the
// bulk blob-transfer client, whose individual requests are deliberately bounded
// by the transfer context (a whole-object download may legitimately take longer
// than 30s).
func hubHTTP(fallback *http.Client) *http.Client {
	base := embeddedClient.Load()
	if base == nil {
		return fallback
	}
	var timeout time.Duration
	if fallback != nil {
		timeout = fallback.Timeout
	}
	if timeout <= 0 && fallback != blobTransferClient {
		timeout = defaultEmbeddedTimeout
	}
	return &http.Client{
		Transport:     base.Transport,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
		Timeout:       timeout,
	}
}

// hubWebSocket returns dial options for Hub WebSocket traffic. A websocket is
// long-lived, so it must not inherit an HTTP timeout; the control context bounds
// it instead.
func hubWebSocket(options *websocket.DialOptions) *websocket.DialOptions {
	if client := embeddedClient.Load(); client != nil && options.HTTPClient == nil {
		options.HTTPClient = client
	}
	return options
}
