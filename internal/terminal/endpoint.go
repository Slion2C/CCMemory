package terminal

import (
	"errors"
	"net"
	"os"
	"path/filepath"

	"agentrepo/internal/terminal/internal/records"
)

// validLaunchID accepts only the 32 lowercase hex characters Manager.Launch
// generates, so path traversal cannot select another file.
func validLaunchID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func (m *Manager) Endpoint(id string) (WorkerEndpoint, error) {
	if !validLaunchID(id) {
		return WorkerEndpoint{}, Launchf("无效的终端 ID")
	}
	base := filepath.Join(m.Dir, "launches", id)
	spec, err := records.Read[Spec](base + ".json")
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return WorkerEndpoint{}, Launchf("终端尚未就绪或已退出，请刷新后重试")
		}
		return WorkerEndpoint{}, Launchf("终端启动登记已损坏，请重新打开会话")
	}
	if spec.ID != id {
		return WorkerEndpoint{}, Launchf("终端启动登记与请求的终端不一致")
	}
	ep, err := records.Read[WorkerEndpoint](base + ".endpoint")
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return WorkerEndpoint{}, Launchf("终端尚未就绪或已退出，请刷新后重试")
		}
		return WorkerEndpoint{}, Launchf("终端连接信息已损坏，请重新打开会话")
	}
	host, port, err := net.SplitHostPort(ep.Address)
	if err != nil || host != "127.0.0.1" || port == "" {
		return WorkerEndpoint{}, Launchf("终端连接地址不是本机回环地址")
	}
	if ep.Token == "" {
		return WorkerEndpoint{}, Launchf("终端连接凭据缺失，请重新打开会话")
	}
	return ep, nil
}

type WorkerEndpoint struct {
	Address string `json:"address"`
	Token   string `json:"token"`
}
