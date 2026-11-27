package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// fakeIPNets are the ranges Clash-style clients answer with when their DNS is
// hijacked (fake-ip mode). Such an address is a placeholder, never a reachable
// server, so the proxy drops it instead of dialing into the tunnel device.
var fakeIPNets = []*net.IPNet{
	mustCIDR("28.0.0.0/8"),
	mustCIDR("198.18.0.0/15"),
}

// controlPlaneFallback keeps the proxy usable when the configured DNS servers
// are themselves hijacked or unreachable. Only the Tailscale control plane is
// listed; every other name has to resolve normally.
var controlPlaneFallback = map[string][]string{
	"controlplane.tailscale.com": {
		"2606:b740:49::105", "2606:b740:49::106", "2606:b740:49::109",
		"192.200.0.101", "192.200.0.102", "192.200.0.107",
	},
}

func mustCIDR(value string) *net.IPNet {
	_, network, err := net.ParseCIDR(value)
	if err != nil {
		panic(err)
	}
	return network
}

// allowedHost limits the proxy to Tailscale control plane names. Anything else
// is refused, so a stray HTTPS_PROXY cannot turn this into a general proxy.
func allowedHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "log.tailscale.io" {
		return true
	}
	return host == "tailscale.com" || strings.HasSuffix(host, ".tailscale.com")
}

// allowedPort keeps the proxy on TLS and plain control plane ports only.
func allowedPort(port string) bool {
	return port == "443" || port == "80"
}

// filterUsableAddresses removes fake-ip placeholders and anything that fails to
// parse, preserving the resolver's order so IPv6 preference still applies.
func filterUsableAddresses(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		ip := net.ParseIP(value)
		if ip == nil {
			continue
		}
		if containsAddress(fakeIPNets, ip) {
			continue
		}
		out = append(out, ip.String())
	}
	return out
}

func containsAddress(networks []*net.IPNet, ip net.IP) bool {
	for _, network := range networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// newResolver asks exactly one pinned DNS server. Using a dedicated resolver
// avoids the OS one, whose "any:53" hijack by a local Clash TUN would answer
// with fake-ip placeholders for the control plane.
func newResolver(server string) *net.Resolver {
	if server == "" {
		return net.DefaultResolver
	}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dialer := net.Dialer{Timeout: 3 * time.Second}
			return dialer.DialContext(ctx, "udp", server)
		},
	}
}

// lookupFunc resolves a host to literal addresses: IPv6 when ipv6 is true.
type lookupFunc func(ctx context.Context, host string, ipv6 bool) ([]string, error)

// dialFunc matches net.Dialer.DialContext so tests can inject failures.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

type tunnel struct {
	dial          dialFunc
	lookup        lookupFunc
	localProxy    string
	lookupTimeout time.Duration
	v6Timeout     time.Duration
	proxyTimeout  time.Duration
	v4Timeout     time.Duration
}

// lookupControlPlane queries the pinned DNS servers in order and falls back to
// the published control plane addresses for that one host.
func lookupControlPlane(servers []string) lookupFunc {
	return func(ctx context.Context, host string, ipv6 bool) ([]string, error) {
		network := "ip4"
		if ipv6 {
			network = "ip6"
		}
		for _, server := range servers {
			addrs, err := newResolver(server).LookupIP(ctx, network, host)
			if err != nil {
				continue
			}
			text := make([]string, 0, len(addrs))
			for _, addr := range addrs {
				text = append(text, addr.String())
			}
			if usable := filterUsableAddresses(text); len(usable) > 0 {
				return usable, nil
			}
		}
		if fallback, ok := controlPlaneFallback[strings.ToLower(strings.TrimSuffix(host, "."))]; ok {
			usable := filterUsableAddresses(fallback)
			kept := usable[:0]
			for _, addr := range usable {
				if ip := net.ParseIP(addr); ip != nil && (ip.To4() == nil) == ipv6 {
					kept = append(kept, addr)
				}
			}
			if len(kept) > 0 {
				return kept, nil
			}
		}
		return nil, errors.New("no usable address")
	}
}

// open dials the control plane with a three-step fallback: native IPv6, then a
// local Clash-style proxy, then native IPv4. Each step exists for a real
// network: dual stack without a proxy, IPv4-only behind a proxy, IPv4-only
// without one.
func (t *tunnel) open(ctx context.Context, host, port string) (net.Conn, error) {
	failures := make([]string, 0, 3)

	conn, err := t.dialFamily(ctx, host, port, true, t.v6Timeout)
	if err == nil {
		return conn, nil
	}
	failures = append(failures, "ipv6: "+err.Error())

	if t.localProxy != "" {
		conn, err = t.dialViaProxy(ctx, host, port)
		if err == nil {
			return conn, nil
		}
		failures = append(failures, "proxy: "+err.Error())
	}

	conn, err = t.dialFamily(ctx, host, port, false, t.v4Timeout)
	if err == nil {
		return conn, nil
	}
	failures = append(failures, "ipv4: "+err.Error())

	return nil, fmt.Errorf("control plane unreachable (%s)", strings.Join(failures, "; "))
}

// dialFamily resolves and dials one address family within its own budget so a
// dead IPv6 route costs seconds, not the whole request. Resolution gets a
// separate, longer budget: a slow DNS answer must not eat the dial window and
// silently skip the family it was meant to test.
func (t *tunnel) dialFamily(ctx context.Context, host, port string, ipv6 bool, budget time.Duration) (net.Conn, error) {
	lookupBudget := t.lookupTimeout
	if lookupBudget <= 0 {
		lookupBudget = 5 * time.Second
	}
	lookupCtx, cancelLookup := context.WithTimeout(ctx, lookupBudget)
	addrs, err := t.lookup(lookupCtx, host, ipv6)
	cancelLookup()
	if err != nil {
		return nil, err
	}

	if budget <= 0 {
		budget = 2 * time.Second
	}
	levelCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	network := "tcp4"
	if ipv6 {
		network = "tcp6"
	}
	var last error
	for _, addr := range addrs {
		conn, err := t.dial(levelCtx, network, net.JoinHostPort(addr, port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	if last == nil {
		last = errors.New("no address")
	}
	return nil, last
}

// dialViaProxy tunnels through the local Clash-style mixed port with CONNECT.
// This is the only step that needs the user to have started their proxy.
func (t *tunnel) dialViaProxy(ctx context.Context, host, port string) (net.Conn, error) {
	budget := t.proxyTimeout
	if budget <= 0 {
		budget = 4 * time.Second
	}
	proxyCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	conn, err := t.dial(proxyCtx, "tcp", t.localProxy)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
		}
	}()
	if deadline, set := proxyCtx.Deadline(); set {
		_ = conn.SetDeadline(deadline)
	}

	target := net.JoinHostPort(host, port)
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", response.Status)
	}
	// CONNECT responses carry no body; drop the per-request deadline so the
	// tunnel stays open for the daemon's long-lived connection.
	_ = conn.SetDeadline(time.Time{})
	ok = true
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

// bufferedConn keeps bytes the CONNECT handshake already read past the headers.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// closeWriter is implemented by TCP and bufferedConn; half-closing lets each
// direction finish independently instead of waiting on a full close.
type closeWriter interface {
	CloseWrite() error
}

func closeWrite(conn net.Conn) {
	if writer, ok := conn.(closeWriter); ok {
		_ = writer.CloseWrite()
		return
	}
	_ = conn.Close()
}
