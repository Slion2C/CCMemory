package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"github.com/coder/websocket"
)

// The Hub must answer a Runner's relay claim with the ready frame before it
// publishes the relay and before any viewer can cause a demand frame. Otherwise
// a browser attaching concurrently can make the Hub send demand(true) ahead of
// ready, which an older Runner treats as terminal control input.
func TestRelayReadyArrivesBeforeAnyDemandFrame(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	srv.Devices = demandDevices{srv.Devices}
	token := pairBlobDevice(t, srv, "dev_readyorder", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)
	connectOnlyLineage(t, srv, st, "readyorder", "dev_readyorder", "rt-dev_readyorder")

	r := sessions.RunView{ID: "readyorder-run", DeviceID: "dev_readyorder", RuntimeID: "rt-dev_readyorder", NativeKey: "claude:readyorder"}
	e, err := srv.Executions.Apply(context.Background(), "readyorder", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(context.Background(), "readyorder", sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	wsBase := "ws" + strings.TrimPrefix(server.URL, "http")
	up, _, err := websocket.Dial(context.Background(), wsBase+"/api/hub/executions/readyorder/relay", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer up.CloseNow()
	raw, _ := json.Marshal(claim)
	if err = up.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}

	// Race a viewer against the relay handshake: it may be answered with 409
	// until the relay is published, but once it attaches its demand frame must
	// queue after the ready frame.
	attached := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			conn, _, dialErr := websocket.Dial(context.Background(), wsBase+"/api/hub/executions/readyorder/terminal", &websocket.DialOptions{HTTPHeader: headerCookie(admin)})
			if dialErr != nil {
				time.Sleep(2 * time.Millisecond)
				continue
			}
			close(attached)
			go func() {
				<-stop
				_ = conn.CloseNow()
			}()
			return
		}
	}()

	kind, first := readRelayFrame(t, up, 3*time.Second)
	if kind != websocket.MessageText {
		t.Fatalf("first relay frame kind = %v", kind)
	}
	ready, ok := wire.RelayReady(first)
	if !ok || !ready.Demand {
		t.Fatalf("first relay frame is not the demand-capable ready frame: %s", first)
	}
	select {
	case <-attached:
	case <-time.After(2 * time.Second):
		t.Fatal("browser terminal never attached during the ready-order check")
	}
	// The viewer's arrival is the only source of a demand frame; it must follow
	// the already-delivered ready frame and report the active subscription.
	kind, second := readRelayFrame(t, up, 3*time.Second)
	if kind != websocket.MessageText {
		t.Fatalf("second relay frame kind = %v", kind)
	}
	if active, ok := wire.DemandActive(second); !ok || !active {
		t.Fatalf("first demand frame = %s", second)
	}
}
