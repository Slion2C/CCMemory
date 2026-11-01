package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agentrepo/internal/model"
)

func TestRevokeDropsSilentSocketsWithoutHandshake(t *testing.T) {
	srv, _, _, _, _ := newHubServer(t)
	ctx := context.Background()
	pairing, err := srv.Devices.CreatePairing(ctx, "desk", nil)
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev-silent01"
	token, err := srv.Devices.Pair(ctx, model.PairRequest{
		Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt-silent01", Name: "desk",
	})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	host := strings.TrimPrefix(httpSrv.URL, "http://")
	srv.AllowedHosts[strings.ToLower(host)] = true

	dial := func() *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "ws://"+host+"/api/hub/runner/ws", &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn
	}
	first := dial()
	second := dial()
	// Neither peer reads, so a graceful close handshake cannot finish.

	admin := loginAdmin(t, srv)
	started := time.Now()
	revoked := hubCall(t, srv, http.MethodPost, "/api/hub/devices/"+deviceID+"/revoke", "", "{}", "http://127.0.0.1:7433", headerCookie(admin))
	if revoked.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", revoked.Code, revoked.Body.String())
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("revoke waited %s for the close handshake", elapsed)
	}
	for _, conn := range []*websocket.Conn{first, second} {
		readCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, _, err := conn.Read(readCtx)
		cancel()
		if err == nil {
			t.Fatal("silent socket stayed open after revoke")
		}
	}
}
