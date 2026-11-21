package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// requestTimeout bounds reading one CONNECT request. Without it a half-open
// client would pin a goroutine forever.
const requestTimeout = 15 * time.Second

type config struct {
	listen        string
	localProxy    string
	dnsServers    []string
	lookupTimeout time.Duration
	v6Timeout     time.Duration
	proxyTimeout  time.Duration
	v4Timeout     time.Duration
}

func splitServers(value string) []string {
	servers := make([]string, 0, 4)
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			servers = append(servers, part)
		}
	}
	return servers
}

// validateListen refuses a non-loopback bind: this proxy exists only for the
// local daemon's HTTPS_PROXY and must never be reachable from the network.
func validateListen(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", address, err)
	}
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("listen address %q is not loopback", address)
		}
	}
	if _, err := net.LookupPort("tcp", port); err != nil {
		return fmt.Errorf("invalid listen port %q: %w", port, err)
	}
	return nil
}

func newTunnel(cfg config) *tunnel {
	return &tunnel{
		dial:          (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		lookup:        lookupControlPlane(cfg.dnsServers),
		localProxy:    cfg.localProxy,
		lookupTimeout: cfg.lookupTimeout,
		v6Timeout:     cfg.v6Timeout,
		proxyTimeout:  cfg.proxyTimeout,
		v4Timeout:     cfg.v4Timeout,
	}
}

func main() {
	var cfg config
	var dns string
	flag.StringVar(&cfg.listen, "listen", "127.0.0.1:7899", "loopback address for the control plane proxy")
	flag.StringVar(&cfg.localProxy, "fallback-proxy", "127.0.0.1:7890", "local Clash-style mixed port used when direct IPv6 fails (empty disables)")
	flag.StringVar(&dns, "dns", "223.5.5.5:53,119.29.29.29:53", "DNS servers tried in order, bypassing a local fake-ip hijack")
	flag.DurationVar(&cfg.lookupTimeout, "lookup-timeout", 5*time.Second, "budget for resolving one address family")
	flag.DurationVar(&cfg.v6Timeout, "ipv6-timeout", 2*time.Second, "budget for the native IPv6 attempt")
	flag.DurationVar(&cfg.proxyTimeout, "proxy-timeout", 4*time.Second, "budget for the local proxy attempt")
	flag.DurationVar(&cfg.v4Timeout, "ipv4-timeout", 5*time.Second, "budget for the native IPv4 attempt")
	flag.Parse()

	cfg.dnsServers = splitServers(dns)
	cfg.localProxy = strings.TrimSpace(cfg.localProxy)
	if err := validateListen(cfg.listen); err != nil {
		log.Print(err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Print(err)
		os.Exit(1)
	}
}

// run serves until ctx is cancelled. It is separate from main so tests can bind
// an ephemeral port and cancel cleanly.
func run(ctx context.Context, cfg config) error {
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	log.Printf("listening %s (Tailscale control plane only; fallback proxy %s)", listener.Addr(), orNone(cfg.localProxy))
	defer listener.Close()

	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()

	tunnel := newTunnel(cfg)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return net.ErrClosed
			}
			// A transient accept error must not kill a long-lived supervisor.
			continue
		}
		go handleConn(conn, tunnel)
	}
}

func orNone(value string) string {
	if value == "" {
		return "disabled"
	}
	return value
}

// handleConn answers one CONNECT request. Only Tailscale control plane names
// are accepted; everything else is refused so the port stays single-purpose.
func handleConn(conn net.Conn, tunnel *tunnel) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(requestTimeout))

	reader := bufio.NewReader(conn)
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	if request.Method != http.MethodConnect {
		writeStatus(conn, "405 Method Not Allowed")
		return
	}
	host, port, err := net.SplitHostPort(request.Host)
	if err != nil {
		writeStatus(conn, "400 Bad Request")
		return
	}
	if !allowedHost(host) || !allowedPort(port) {
		log.Printf("refused %s: not a Tailscale control plane target", request.Host)
		writeStatus(conn, "403 Forbidden")
		return
	}

	// The dial has its own budgets, so drop the request deadline first.
	_ = conn.SetDeadline(time.Time{})
	upstream, err := tunnel.open(context.Background(), host, port)
	if err != nil {
		log.Printf("dial %s: %v", request.Host, err)
		writeStatus(conn, "502 Bad Gateway")
		return
	}
	defer upstream.Close()

	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	done := make(chan struct{}, 1)
	go func() {
		_, _ = io.Copy(upstream, reader)
		closeWrite(upstream)
		done <- struct{}{}
	}()
	_, _ = io.Copy(conn, upstream)
	closeWrite(conn)
	<-done
}

func writeStatus(conn net.Conn, status string) {
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", status)
}
