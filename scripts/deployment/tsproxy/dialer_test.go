package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func pipeConn(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	left, right := net.Pipe()
	t.Cleanup(func() {
		_ = left.Close()
		_ = right.Close()
	})
	return left, right
}

// closedAddr returns a loopback address with nothing listening on it, so a dial
// fails immediately instead of waiting for a timeout.
func closedAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return address
}

// startMockProxy serves one CONNECT request per connection. A 200 answer then
// echoes whatever the client sends, which is enough to prove the tunnel works.
func startMockProxy(t *testing.T, status string) (address string, targets <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	seen := make(chan string, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				request, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				select {
				case seen <- request.Host:
				default:
				}
				if status != "200 Connection Established" {
					_, _ = fmt.Fprintf(conn, "HTTP/1.1 %s\r\nContent-Length: 0\r\n\r\n", status)
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				_, _ = io.Copy(io.Discard, conn)
			}(conn)
		}
	}()
	return listener.Addr().String(), seen
}

func testTunnel(dial dialFunc, lookup lookupFunc) *tunnel {
	return &tunnel{
		dial:          dial,
		lookup:        lookup,
		localProxy:    "127.0.0.1:7890",
		lookupTimeout: time.Second,
		v6Timeout:     time.Second,
		proxyTimeout:  time.Second,
		v4Timeout:     time.Second,
	}
}

func TestAllowedHost(t *testing.T) {
	allowed := []string{"tailscale.com", "controlplane.tailscale.com", "ControlPlane.Tailscale.COM.", "log.tailscale.io"}
	for _, host := range allowed {
		if !allowedHost(host) {
			t.Errorf("allowedHost(%q) = false, want true", host)
		}
	}
	denied := []string{"", "example.com", "tailscale.com.example.com", "nottailscale.com", "log.tailscale.io.example.com"}
	for _, host := range denied {
		if allowedHost(host) {
			t.Errorf("allowedHost(%q) = true, want false", host)
		}
	}
}

func TestAllowedPort(t *testing.T) {
	for _, port := range []string{"443", "80"} {
		if !allowedPort(port) {
			t.Errorf("allowedPort(%q) = false, want true", port)
		}
	}
	for _, port := range []string{"", "22", "8080", "4433"} {
		if allowedPort(port) {
			t.Errorf("allowedPort(%q) = true, want false", port)
		}
	}
}

func TestFilterUsableAddressesDropsFakeIP(t *testing.T) {
	input := []string{"28.0.0.15", "198.18.0.1", "not-an-ip", "2606:b740:49::105", "192.200.0.101"}
	got := filterUsableAddresses(input)
	want := []string{"2606:b740:49::105", "192.200.0.101"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("filterUsableAddresses = %v, want %v", got, want)
	}
}

func TestSplitServers(t *testing.T) {
	got := splitServers(" 223.5.5.5:53 , ,119.29.29.29:53 ")
	want := []string{"223.5.5.5:53", "119.29.29.29:53"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("splitServers = %v, want %v", got, want)
	}
}

func TestValidateListen(t *testing.T) {
	for _, address := range []string{"127.0.0.1:7899", "localhost:7899", "[::1]:7899", "127.0.0.1:0"} {
		if err := validateListen(address); err != nil {
			t.Errorf("validateListen(%q) = %v, want nil", address, err)
		}
	}
	for _, address := range []string{"0.0.0.0:7899", "192.168.1.5:7899", "[::]:7899", ":7899", "127.0.0.1", "127.0.0.1:notaport"} {
		if err := validateListen(address); err == nil {
			t.Errorf("validateListen(%q) = nil, want error", address)
		}
	}
}

func TestOpenPrefersNativeIPv6(t *testing.T) {
	v6, _ := pipeConn(t)
	var mu sync.Mutex
	calls := []string{}
	tunnel := testTunnel(func(_ context.Context, network, _ string) (net.Conn, error) {
		mu.Lock()
		calls = append(calls, network)
		mu.Unlock()
		if network == "tcp6" {
			return v6, nil
		}
		return nil, errors.New("unexpected network " + network)
	}, func(_ context.Context, _ string, ipv6 bool) ([]string, error) {
		if ipv6 {
			return []string{"2606:b740:49::105"}, nil
		}
		return []string{"192.200.0.101"}, nil
	})

	conn, err := tunnel.open(context.Background(), "controlplane.tailscale.com", "443")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if conn == nil {
		t.Fatal("open returned nil conn")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0] != "tcp6" {
		t.Fatalf("dial calls = %v, want only tcp6", calls)
	}
}

func TestOpenFallsBackToLocalProxy(t *testing.T) {
	proxy, targets := startMockProxy(t, "200 Connection Established")
	tunnel := testTunnel(func(_ context.Context, network, address string) (net.Conn, error) {
		if network == "tcp6" {
			return nil, errors.New("ipv6 unreachable")
		}
		if network == "tcp" && address == proxy {
			return net.Dial("tcp", proxy)
		}
		return nil, errors.New("unexpected dial " + network + " " + address)
	}, func(_ context.Context, _ string, ipv6 bool) ([]string, error) {
		if ipv6 {
			return []string{"2606:b740:49::105"}, nil
		}
		return []string{"192.200.0.101"}, nil
	})
	tunnel.localProxy = proxy

	conn, err := tunnel.open(context.Background(), "controlplane.tailscale.com", "443")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer conn.Close()
	select {
	case got := <-targets:
		if got != "controlplane.tailscale.com:443" {
			t.Fatalf("proxy CONNECT target = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("local proxy never received a CONNECT request")
	}
}

// A slow DNS answer must not consume the dial budget of the family it was
// resolving, or IPv6 would be silently skipped on networks with a laggy resolver.
func TestSlowLookupDoesNotConsumeDialBudget(t *testing.T) {
	v6, _ := pipeConn(t)
	tunnel := testTunnel(func(_ context.Context, network, _ string) (net.Conn, error) {
		if network != "tcp6" {
			return nil, errors.New("unexpected network " + network)
		}
		return v6, nil
	}, func(_ context.Context, _ string, ipv6 bool) ([]string, error) {
		time.Sleep(300 * time.Millisecond)
		if ipv6 {
			return []string{"2606:b740:49::105"}, nil
		}
		return []string{"192.200.0.101"}, nil
	})
	tunnel.v6Timeout = 100 * time.Millisecond

	conn, err := tunnel.open(context.Background(), "controlplane.tailscale.com", "443")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if conn != v6 {
		t.Fatal("expected the IPv6 conn even though the lookup was slower than the dial budget")
	}
}

func TestOpenFallsBackToNativeIPv4WithoutProxy(t *testing.T) {
	v4, _ := pipeConn(t)
	var proxyUsed bool
	tunnel := testTunnel(func(_ context.Context, network, _ string) (net.Conn, error) {
		if network == "tcp6" {
			return nil, errors.New("ipv6 unreachable")
		}
		if network == "tcp" {
			proxyUsed = true
			return nil, errors.New("proxy must not be used")
		}
		return v4, nil
	}, func(_ context.Context, _ string, ipv6 bool) ([]string, error) {
		if ipv6 {
			return []string{"2606:b740:49::105"}, nil
		}
		return []string{"192.200.0.101"}, nil
	})
	tunnel.localProxy = ""

	conn, err := tunnel.open(context.Background(), "controlplane.tailscale.com", "443")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if conn == nil {
		t.Fatal("open returned nil conn")
	}
	if proxyUsed {
		t.Fatal("proxy dialed despite -fallback-proxy being empty")
	}
}

func TestOpenProxyRejectionFallsBackToIPv4(t *testing.T) {
	proxy, _ := startMockProxy(t, "403 Forbidden")
	v4, _ := pipeConn(t)
	tunnel := testTunnel(func(_ context.Context, network, address string) (net.Conn, error) {
		switch network {
		case "tcp6":
			return nil, errors.New("ipv6 unreachable")
		case "tcp":
			return net.Dial("tcp", proxy)
		default:
			return v4, nil
		}
	}, func(_ context.Context, _ string, ipv6 bool) ([]string, error) {
		if ipv6 {
			return []string{"2606:b740:49::105"}, nil
		}
		return []string{"192.200.0.101"}, nil
	})
	tunnel.localProxy = proxy

	conn, err := tunnel.open(context.Background(), "controlplane.tailscale.com", "443")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if conn != v4 {
		t.Fatal("expected the native IPv4 conn after the local proxy refused the tunnel")
	}
}

func TestOpenReportsEveryFailedStage(t *testing.T) {
	proxy := closedAddr(t)
	tunnel := testTunnel(func(_ context.Context, network, address string) (net.Conn, error) {
		if network == "tcp" && address == proxy {
			return net.Dial("tcp", proxy)
		}
		return nil, errors.New(network + " refused")
	}, func(_ context.Context, _ string, ipv6 bool) ([]string, error) {
		if ipv6 {
			return []string{"2606:b740:49::105"}, nil
		}
		return []string{"192.200.0.101"}, nil
	})
	tunnel.localProxy = proxy

	_, err := tunnel.open(context.Background(), "controlplane.tailscale.com", "443")
	if err == nil {
		t.Fatal("open succeeded, want error")
	}
	for _, stage := range []string{"ipv6:", "proxy:", "ipv4:"} {
		if !strings.Contains(err.Error(), stage) {
			t.Errorf("error %q missing stage %q", err.Error(), stage)
		}
	}
}

// serveOne runs handleConn against a real loopback listener, because bufio over
// net.Pipe deadlocks when both sides write before reading.
func serveOne(t *testing.T, tunnel *tunnel) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		handleConn(conn, tunnel)
	}()
	return listener.Addr().String()
}

func dialAndRequest(t *testing.T, address, request string) *http.Response {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write: %v", err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return response
}

func TestHandleConnRefusesNonTailscaleTarget(t *testing.T) {
	var dialed bool
	address := serveOne(t, testTunnel(func(_ context.Context, network, _ string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("must not dial " + network)
	}, func(_ context.Context, _ string, _ bool) ([]string, error) {
		dialed = true
		return nil, errors.New("must not resolve")
	}))

	response := dialAndRequest(t, address, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", response.StatusCode)
	}
	if dialed {
		t.Fatal("refused target was dialed")
	}
}

func TestHandleConnRequiresConnect(t *testing.T) {
	address := serveOne(t, testTunnel(func(_ context.Context, network, _ string) (net.Conn, error) {
		return nil, errors.New("must not dial " + network)
	}, func(_ context.Context, _ string, _ bool) ([]string, error) {
		return nil, errors.New("must not resolve")
	}))

	response := dialAndRequest(t, address, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", response.StatusCode)
	}
}

func TestHandleConnTunnelsWhitelistedTarget(t *testing.T) {
	upstream, upstreamPeer := pipeConn(t)
	address := serveOne(t, testTunnel(func(_ context.Context, network, _ string) (net.Conn, error) {
		if network != "tcp6" {
			return nil, errors.New("unexpected network " + network)
		}
		return upstream, nil
	}, func(_ context.Context, _ string, _ bool) ([]string, error) {
		return []string{"2606:b740:49::105"}, nil
	}))

	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "CONNECT controlplane.tailscale.com:443 HTTP/1.1\r\nHost: controlplane.tailscale.com:443\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	payload := "noise-handshake"
	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	buffer := make([]byte, len(payload))
	if _, err := io.ReadFull(upstreamPeer, buffer); err != nil {
		t.Fatalf("read tunneled payload: %v", err)
	}
	if string(buffer) != payload {
		t.Fatalf("tunneled payload = %q, want %q", buffer, payload)
	}
}

func TestRunStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, config{
			listen:     "127.0.0.1:0",
			dnsServers: []string{"223.5.5.5:53"},
			v6Timeout:  time.Second,
			v4Timeout:  time.Second,
		})
	}()
	time.Sleep(150 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("run returned %v, want net.ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop after cancel")
	}
}
