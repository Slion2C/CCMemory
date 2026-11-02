package httpapi

import (
	"context"
	"net/http"

	terminal "agentrepo/internal/terminal"

	"github.com/coder/websocket"
)

func ConnectTerminal(m TerminalService, ctx context.Context, id string) (*websocket.Conn, error) {
	ep, err := m.Endpoint(id)
	if err != nil {
		return nil, err
	}
	conn, _, err := websocket.Dial(ctx, "ws://"+ep.Address+"/terminal", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + ep.Token}}})
	if err != nil {
		return nil, terminal.Launchf("无法连接终端 Worker：%v", err)
	}
	return conn, nil
}
