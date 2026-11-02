// Package agentstate exports one Agent session's native files as an explicit,
// content-addressed package and prepares that package for a native resume on
// another machine.
//
// It never launches an Agent session. The only native commands it runs are the
// bounded readiness probes (version and agent-specific login status), with a
// closed stdin, no PTY, a three-second deadline and a 512-byte output cap.
package agentstate

import (
	"errors"
	"strconv"
	"time"
)

// The first supported Agent combination; Codex has separate bounds in codex.go.
// Bump these only after the real
// cross-machine probe in docs/m1.1/state-package-probe.md passes again.
const (
	// Agent is the original default Agent, retained for existing callers.
	Agent = "claude"
	// ManifestFormat versions the canonical package manifest.
	ManifestFormat = "agentrepo.native-state/1"
	// MinCLIVersion is the lowest supported Claude Code version, inclusive.
	MinCLIVersion = "2.1.296"
	// MaxCLIVersion is the first unsupported version, exclusive.
	MaxCLIVersion = "2.2.0"
)

const (
	maxLineBytes  = 16 << 20
	maxProbeBytes = 512
	probeTimeout  = 3 * time.Second
	// maxAgentDataBytes bounds the adapter-owned manifest extension. It is
	// settings, not session content, so a small cap keeps the manifest atomic.
	maxAgentDataBytes = 1 << 20
)

// Sentinel errors classify every blocked export or restore. Callers must fail
// closed and surface the wrapped detail; none of them permits falling back to a
// blank session.
var (
	ErrUnsupportedAgent       = errors.New("暂不支持该 Agent 的原生状态包")
	ErrInvalidManifest        = errors.New("原生状态包清单无效")
	ErrUnsafePath             = errors.New("路径不安全，已拒绝")
	ErrIncompleteTranscript   = errors.New("原生记录不完整，可能仍在写入")
	ErrSessionMismatch        = errors.New("原生记录的会话身份或工作目录不一致")
	ErrCLIVersionUnsupported  = errors.New("原生记录由不受支持的 Agent CLI 版本写入")
	ErrCLIVersionIncompatible = errors.New("目标 Agent CLI 版本不在兼容范围内")
	ErrAuthNotReady           = errors.New("目标设备 Agent 认证未就绪")
	ErrTargetOSMismatch       = errors.New("恢复计划必须在目标操作系统上计算")
	ErrTargetHomeMissing      = errors.New("目标 Agent 配置目录不可用")
	ErrTargetCWDMissing       = errors.New("目标工作目录不可用")
	ErrTargetCollision        = errors.New("目标位置已有不同的会话内容")
	ErrPlanChanged            = errors.New("恢复计划生成后文件或目标发生变化")
	ErrDigestMismatch         = errors.New("内容哈希不一致")
	ErrSourceChanged          = errors.New("导出期间原生记录发生变化")
	ErrCLIUnavailable         = errors.New("找不到 Agent CLI 可执行文件")
	ErrProbeFailed            = errors.New("无法读取 Agent CLI 状态")
	ErrOversizedRecord        = errors.New("单条原生记录过大，已拒绝")
)

// Version is one Claude Code semantic version.
type Version struct {
	Major int
	Minor int
	Patch int
}

var (
	minCLIVersion = mustParseVersion(MinCLIVersion)
	maxCLIVersion = mustParseVersion(MaxCLIVersion)
)

func mustParseVersion(raw string) Version {
	v, ok := ParseVersion(raw)
	if !ok {
		panic("agentstate: invalid locked CLI version " + strconv.Quote(raw))
	}
	return v
}

// ParseVersion returns the first X.Y.Z sequence in raw. Claude prints
// "2.1.316 (Claude Code)" and may append build metadata; only the leading
// numeric triple is meaningful here.
func ParseVersion(raw string) (Version, bool) {
	for i := 0; i < len(raw); i++ {
		if !isDigit(raw[i]) {
			continue
		}
		major, j, ok := parseNumber(raw, i)
		if !ok || j >= len(raw) || raw[j] != '.' {
			continue
		}
		minor, k, ok := parseNumber(raw, j+1)
		if !ok || k >= len(raw) || raw[k] != '.' {
			continue
		}
		patch, _, ok := parseNumber(raw, k+1)
		if !ok {
			continue
		}
		return Version{Major: major, Minor: minor, Patch: patch}, true
	}
	return Version{}, false
}

func parseNumber(raw string, start int) (int, int, bool) {
	end := start
	for end < len(raw) && isDigit(raw[end]) {
		end++
	}
	if end == start || end-start > 9 {
		return 0, end, false
	}
	n, err := strconv.Atoi(raw[start:end])
	if err != nil {
		return 0, end, false
	}
	return n, end, true
}

// Compare returns -1, 0 or 1 like strings.Compare.
func (v Version) Compare(other Version) int {
	if v.Major != other.Major {
		return compareInt(v.Major, other.Major)
	}
	if v.Minor != other.Minor {
		return compareInt(v.Minor, other.Minor)
	}
	return compareInt(v.Patch, other.Patch)
}

func compareInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// String renders v as X.Y.Z.
func (v Version) String() string {
	return strconv.Itoa(v.Major) + "." + strconv.Itoa(v.Minor) + "." + strconv.Itoa(v.Patch)
}

// supportedVersion reports whether v falls in an adapter's locked,
// probe-verified range.
func versionInRange(adapter Adapter, v Version) bool {
	minVersion, maxVersion := adapter.VersionRange()
	return v.Compare(minVersion) >= 0 && v.Compare(maxVersion) < 0
}

// SupportedVersion reports whether v falls in the locked Claude Code range.
func SupportedVersion(v Version) bool {
	return versionInRange(claudeAdapter{}, v)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func validSHA256(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
