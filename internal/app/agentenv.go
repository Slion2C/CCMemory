package app

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"agentrepo/internal/terminal"
)

// agentEnvironment expands the Agent proxy configuration into the environment
// handed to every Agent process this service starts.
//
// The local proxy on this class of machine is configured as the Windows system
// proxy, which browsers honour and Rust/Node Agents do not read. Without these
// values an Agent cannot reach its own backend and exits immediately, so the
// values are carried in configuration instead of relying on whoever started the
// Runner.
func agentEnvironment(cfg Config) ([]string, error) {
	proxy := strings.TrimSpace(cfg.AgentProxy)
	if proxy == "" {
		if strings.TrimSpace(cfg.AgentNoProxy) != "" {
			return nil, errors.New("--agent-no-proxy 需要同时设置 --agent-proxy")
		}
		return nil, nil
	}
	if err := validateProxyURL(proxy); err != nil {
		return nil, err
	}
	// Loopback is always exempt: the Hub, the terminal worker and the hook
	// listener are local, and sending them through the proxy would break them.
	bypass := []string{"127.0.0.1", "localhost", "::1"}
	for _, value := range strings.Split(cfg.AgentNoProxy, ",") {
		entry := strings.TrimSpace(value)
		if entry == "" {
			continue
		}
		if strings.ContainsAny(entry, " \t\r\n") {
			return nil, fmt.Errorf("--agent-no-proxy 条目不能包含空白：%q", entry)
		}
		bypass = append(bypass, entry)
	}
	if cfg.Tailnet && strings.TrimSpace(cfg.TailnetHostname) != "" {
		// The embedded node's own traffic must stay direct even if a future
		// Agent helper talks to it.
		bypass = append(bypass, strings.TrimSpace(cfg.TailnetHostname))
	}
	values := []string{
		"HTTP_PROXY=" + proxy,
		"HTTPS_PROXY=" + proxy,
		"ALL_PROXY=" + proxy,
		"NO_PROXY=" + strings.Join(uniqueOrdinal(bypass), ","),
	}
	return terminal.NormalizeAgentEnv(values)
}

// validateProxyURL accepts only a credential-free http(s) proxy address. The
// value is written to the launch registry on disk, so embedded credentials are
// refused rather than stored.
func validateProxyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("--agent-proxy 不是有效地址：%q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("--agent-proxy 只支持 http/https/socks5：%q", raw)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("--agent-proxy 缺少主机：%q", raw)
	}
	if u.User != nil {
		return errors.New("--agent-proxy 不能包含用户名或口令")
	}
	if u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("--agent-proxy 不能包含路径、查询或片段：%q", raw)
	}
	return nil
}

// uniqueOrdinal keeps the first spelling of each value so the loopback entries
// stay first and the launch record is diff-friendly.
func uniqueOrdinal(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}
