// Package tailnet embeds a Tailscale node inside AgentRepo.
//
// The embedded node is the transport for AgentRepo's own Hub traffic only: the
// Hub can serve its tailnet HTTPS entry point from it, and a Runner can reach
// the Hub through it. Browser, Git and Agent traffic keep their existing paths.
//
// Using a hosted tailnet still requires the Tailscale coordination service to
// register the node, hand it the peers it may reach and their keys, and push
// access policy. Data then flows between devices, directly when a path can be
// found and through a relay otherwise.
package tailnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tailscale.com/tsnet"
)

// Options describe the embedded node.
type Options struct {
	// Dir holds the node identity and keys. It must be private to this user and
	// must be stable, or the node enrols again on every start.
	Dir string
	// Hostname is the name the node presents to the tailnet. Empty uses the
	// binary name.
	Hostname string
	// AuthKey enrols the node without an interactive login. Empty falls back to
	// the state already stored in Dir.
	AuthKey string
	// ControlURL points at a self-hosted coordination server. Empty uses the
	// hosted default.
	ControlURL string
	// Logf receives node diagnostics. Nil discards them.
	Logf func(format string, args ...any)
}

// Node is one running embedded Tailscale node.
type Node struct {
	server *tsnet.Server
	domain string
}

// ErrNoDomain means the node came up without a certificate domain, so it cannot
// be named by an HTTPS URL.
var ErrNoDomain = errors.New("内置 Tailscale 节点没有可用域名")

// Open starts the node and waits until it is connected.
func Open(ctx context.Context, opts Options) (*Node, error) {
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		return nil, errors.New("内置 Tailscale 需要独立的状态目录")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建 Tailscale 状态目录：%w", err)
	}
	server := &tsnet.Server{
		Dir:        dir,
		Hostname:   strings.TrimSpace(opts.Hostname),
		AuthKey:    opts.AuthKey,
		ControlURL: strings.TrimSpace(opts.ControlURL),
	}
	if opts.Logf != nil {
		server.Logf = opts.Logf
	}
	startCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if _, err := server.Up(startCtx); err != nil {
		_ = server.Close()
		if startCtx.Err() != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("内置 Tailscale 节点未能在 3 分钟内上线（首次使用需要完成登录）：%w", err)
		}
		return nil, fmt.Errorf("内置 Tailscale 节点无法上线：%w", err)
	}
	node := &Node{server: server}
	if domains := server.CertDomains(); len(domains) > 0 {
		node.domain = strings.ToLower(strings.TrimSpace(domains[0]))
	}
	return node, nil
}

// Domain is the node's certificate domain, the only name its HTTPS URL may use.
// It is empty when the tailnet has HTTPS certificates disabled.
func (n *Node) Domain() string { return n.domain }

// ListenTLS serves HTTPS on the node's port inside the tailnet. The certificate
// is fetched during the TLS handshake from the tailnet's certificate support.
func (n *Node) ListenTLS() (net.Listener, error) {
	if n.domain == "" {
		return nil, ErrNoDomain
	}
	return n.server.ListenTLS("tcp", ":443")
}

// HTTPClient returns a client whose dials use the embedded node.
func (n *Node) HTTPClient() *http.Client { return n.server.HTTPClient() }

// Close turns the node off.
func (n *Node) Close() error { return n.server.Close() }

// StateDir is the conventional per-data-directory location for node identity.
// It is deliberately not the data root: the node keeps private keys.
func StateDir(dataDir string) string { return filepath.Join(dataDir, "tailnet") }
