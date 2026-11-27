//go:build !windows

package proxysplit

import (
	"errors"
	"os"
	"path/filepath"
)

// System is Windows-only by scope; other platforms get a view that reports an
// unsupported proxy so Local mode simply shows nothing to configure instead of
// silently editing a file it cannot verify.
func Windows() System { return unsupportedSystem{} }

// DefaultOpsRoot is unused off Windows but keeps callers platform-neutral.
func DefaultOpsRoot() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "AgentRepo", "proxysplit")
	}
	return ""
}

type unsupportedSystem struct{}

var errUnsupportedPlatform = errors.New("一键分流仅支持 Windows")

func (unsupportedSystem) ProxyState() (SystemProxyState, error) {
	return SystemProxyState{}, errUnsupportedPlatform
}

func (unsupportedSystem) SetBypass([]string) error { return errUnsupportedPlatform }

func (unsupportedSystem) RunningProcesses() ([]string, error) { return nil, errUnsupportedPlatform }

func (unsupportedSystem) ClientInfo(Client) ClientInfo { return ClientInfo{} }
