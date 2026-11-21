package terminal

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// NormalizeAgentEnv validates launch-scoped Agent environment entries.
//
// The entries travel through the launch registry on disk, so they must never
// carry credentials: a proxy URL with a userinfo component would be written to a
// plain file. Keys that AgentRepo itself owns are refused, because the worker
// uses them for its own channel and for launch-scoped hook injection.
func NormalizeAgentEnv(values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	index := make(map[string]int, len(values))
	for _, raw := range values {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return nil, errors.New("Agent 环境变量不能为空")
		}
		if strings.ContainsFunc(entry, unicode.IsControl) {
			return nil, fmt.Errorf("Agent 环境变量包含控制字符：%q", entry)
		}
		equals := strings.IndexByte(entry, '=')
		if equals <= 0 {
			return nil, fmt.Errorf("Agent 环境变量必须是 KEY=VALUE：%q", entry)
		}
		key := entry[:equals]
		if strings.ContainsFunc(key, func(r rune) bool { return r == ' ' || r == '\t' }) {
			return nil, fmt.Errorf("Agent 环境变量名不能包含空白：%q", key)
		}
		if strings.HasPrefix(strings.ToUpper(key), "AGENTREPO_") {
			return nil, fmt.Errorf("Agent 环境变量不能覆盖 AgentRepo 自用键：%q", key)
		}
		if strings.Contains(entry[equals+1:], "://") && hasUserInfo(entry[equals+1:]) {
			return nil, fmt.Errorf("Agent 环境变量不能包含带凭据的 URL：%q", key)
		}
		// A later duplicate replaces the earlier one, matching how the worker
		// applies the values over its own environment.
		if position, ok := index[strings.ToUpper(key)]; ok {
			out[position] = entry
			continue
		}
		index[strings.ToUpper(key)] = len(out)
		out = append(out, entry)
	}
	return out, nil
}

// hasUserInfo reports a URL whose authority carries credentials.
func hasUserInfo(value string) bool {
	start := strings.Index(value, "://")
	if start < 0 {
		return false
	}
	rest := value[start+3:]
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	return strings.Contains(rest, "@")
}

// MergeAgentEnv applies overrides on top of a base environment. Keys are
// compared case-insensitively, which is how Windows environment variable names
// behave. The worker uses it to give the Agent its launch-scoped values.
func MergeAgentEnv(base, overrides []string) []string {
	if len(overrides) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(overrides))
	replaced := make(map[string]bool, len(overrides))
	override := make(map[string]string, len(overrides))
	for _, entry := range overrides {
		key := strings.SplitN(entry, "=", 2)[0]
		override[strings.ToUpper(key)] = entry
	}
	for _, entry := range base {
		key := strings.SplitN(entry, "=", 2)[0]
		upper := strings.ToUpper(key)
		if value, ok := override[upper]; ok {
			if !replaced[upper] {
				out = append(out, value)
				replaced[upper] = true
			}
			continue
		}
		out = append(out, entry)
	}
	for _, entry := range overrides {
		key := strings.ToUpper(strings.SplitN(entry, "=", 2)[0])
		if replaced[key] {
			continue
		}
		out = append(out, entry)
		replaced[key] = true
	}
	return out
}
