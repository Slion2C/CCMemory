package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agentrepo/internal/model"
)

func TestRuntimeIDStaysAcrossReconnect(t *testing.T) {
	var mu sync.Mutex
	var runtimes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var frame model.RunnerFrame
		if json.Unmarshal(data, &frame) != nil || frame.Type != "hello" {
			return
		}
		mu.Lock()
		runtimes = append(runtimes, frame.RuntimeID)
		mu.Unlock()
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	if err := Save(dir, Identity{DeviceID: "dev_runtime00000000000000000001", Token: "ard_keep"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- (&Client{HubURL: srv.URL, DataDir: dir, Heartbeat: time.Hour}).Run(ctx, nil)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := append([]string(nil), runtimes...)
		mu.Unlock()
		if len(got) >= 2 {
			if got[0] == "" || got[0] != got[1] {
				t.Fatalf("runtime ids = %v", got)
			}
			cancel()
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("client did not stop")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("runner did not reconnect with the same runtime id")
}
