//go:build runnerintegration && (windows || linux)

package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"
	"time"
)

// wireFault operates on real HTTP requests. After gates run only after the Hub
// returned a response, allowing tests to lose an ACK without undoing its commit.
type wireFault struct {
	action, path string
	after, drop  bool
	hit          chan []byte
	release      chan struct{}
	once         sync.Once
}

func (g *wireFault) open() { g.once.Do(func() { close(g.release) }) }

func (g *wireFault) wait(t *testing.T) []byte {
	t.Helper()
	select {
	case raw := <-g.hit:
		return raw
	case <-time.After(45 * time.Second):
		t.Fatalf("fault boundary not reached: action=%s path=%s", g.action, g.path)
		return nil
	}
}

type runnerWire struct {
	server      *httptest.Server
	transport   *http.Transport
	mu          sync.Mutex
	target      *url.URL
	offline     bool
	gates       []*wireFault
	connections map[net.Conn]bool
}

func newRunnerWire(t *testing.T, addr string) *runnerWire {
	w := &runnerWire{transport: http.DefaultTransport.(*http.Transport).Clone(), connections: map[net.Conn]bool{}}
	w.retarget(addr)
	p := &httputil.ReverseProxy{Director: func(r *http.Request) {
		w.mu.Lock()
		target := *w.target
		w.mu.Unlock()
		r.URL.Scheme, r.URL.Host, r.Host = target.Scheme, target.Host, target.Host
	}, Transport: w, ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(rw, "injected transport interruption", http.StatusBadGateway)
	}}
	w.server = httptest.NewUnstartedServer(p)
	w.server.Config.ConnState = func(c net.Conn, state http.ConnState) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if state == http.StateClosed {
			delete(w.connections, c)
		} else {
			w.connections[c] = true
		}
	}
	w.server.Start()
	t.Cleanup(func() { w.outage(true); w.server.Close(); w.transport.CloseIdleConnections() })
	return w
}

func (w *runnerWire) retarget(addr string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.target, _ = url.Parse("http://" + addr)
}

func (w *runnerWire) outage(offline bool) {
	w.mu.Lock()
	w.offline = offline
	var conns []net.Conn
	if offline {
		for c := range w.connections {
			conns = append(conns, c)
		}
	}
	w.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	if offline {
		w.transport.CloseIdleConnections()
	}
}

func (w *runnerWire) fault(t *testing.T, action, path string, after, drop bool) *wireFault {
	g := &wireFault{action: action, path: path, after: after, drop: drop, hit: make(chan []byte, 1), release: make(chan struct{})}
	w.mu.Lock()
	w.gates = append(w.gates, g)
	w.mu.Unlock()
	t.Cleanup(g.open)
	return g
}

func (w *runnerWire) RoundTrip(r *http.Request) (*http.Response, error) {
	var raw []byte
	var err error
	if r.Body != nil {
		raw, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(raw))
	}
	var envelope struct {
		Action string `json:"action"`
	}
	_ = json.Unmarshal(raw, &envelope)
	w.mu.Lock()
	offline := w.offline
	var gate *wireFault
	for i, g := range w.gates {
		if (g.action == "" || g.action == envelope.Action) && (g.path == "" || g.path == r.URL.Path) {
			gate = g
			w.gates = append(w.gates[:i], w.gates[i+1:]...)
			break
		}
	}
	w.mu.Unlock()
	if offline {
		return nil, fmt.Errorf("runner network offline")
	}
	boundary := func() error {
		gate.hit <- append([]byte(nil), raw...)
		select {
		case <-gate.release:
			if gate.drop {
				return fmt.Errorf("lost request or response")
			}
			return nil
		case <-r.Context().Done():
			return r.Context().Err()
		}
	}
	if gate != nil && !gate.after {
		if err := boundary(); err != nil {
			return nil, err
		}
	}
	response, err := w.transport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if gate != nil && gate.after {
		// Read the committed response fully before delaying/dropping its ACK.
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
		if err := boundary(); err != nil {
			_ = response.Body.Close()
			return nil, err
		}
	}
	return response, nil
}
