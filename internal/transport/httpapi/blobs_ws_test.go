package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/transport/hubclient"

	"github.com/coder/websocket"
)

// A slow data-plane transfer must not delay control frames. The heartbeat runs
// over the hijacked websocket while part uploads hold HTTP handlers open.
func TestHeartbeatStaysResponsiveDuringBlobUpload(t *testing.T) {
	srv, _ := newBlobServer(t)
	token := pairBlobDevice(t, srv, "dev-heartbeat01", []string{"/work/a"})
	base := srv.Handler()
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/") {
			time.Sleep(30 * time.Millisecond)
		}
		base.ServeHTTP(w, r)
	}))
	t.Cleanup(httpSrv.Close)
	host := strings.TrimPrefix(httpSrv.URL, "http://")
	srv.AllowedHosts[strings.ToLower(host)] = true

	conn, _, err := websocket.Dial(context.Background(), "ws://"+host+"/api/hub/runner/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	helloCtx, cancelHello := context.WithTimeout(context.Background(), 2*time.Second)
	if err := conn.Write(helloCtx, websocket.MessageText, []byte(`{"type":"hello","runtimeId":"rt-heartbeat01"}`)); err != nil {
		cancelHello()
		t.Fatal(err)
	}
	if _, _, err := conn.Read(helloCtx); err != nil {
		cancelHello()
		t.Fatalf("hello ack: %v", err)
	}
	cancelHello()

	type heartbeatResult struct {
		elapsed time.Duration
		err     error
	}
	// Do not cancel the context used by Read/Write: coder/websocket closes the
	// whole connection when an in-flight operation is canceled. Stop between
	// ticks instead.
	stopHeartbeat := make(chan struct{})
	results := make(chan heartbeatResult, 128)
	var heartbeats sync.WaitGroup
	heartbeats.Go(func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopHeartbeat:
				return
			case <-ticker.C:
			}
			started := time.Now()
			ioCtx, cancelIO := context.WithTimeout(context.Background(), 2*time.Second)
			err := conn.Write(ioCtx, websocket.MessageText, []byte(`{"type":"heartbeat"}`))
			if err == nil {
				_, _, err = conn.Read(ioCtx)
			}
			cancelIO()
			if err != nil {
				results <- heartbeatResult{err: err}
				return
			}
			results <- heartbeatResult{elapsed: time.Since(started)}
		}
	})

	payload := make([]byte, 2<<20)
	for i := range payload {
		payload[i] = byte(i)
	}
	file := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(file, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	client := &hubclient.BlobClient{HubURL: httpSrv.URL, Token: token, Attempts: 2}
	digest, uploadErr := client.Upload(context.Background(), file, hubclient.BlobMeta{Project: "/work/a", PartSize: 64 << 10})

	close(stopHeartbeat)
	heartbeats.Wait()
	close(results)
	var count int
	for result := range results {
		if result.err != nil {
			t.Fatalf("heartbeat failed while uploading: %v", result.err)
		}
		count++
		if result.elapsed > 2*time.Second {
			t.Fatalf("heartbeat ack took %s", result.elapsed)
		}
	}
	if uploadErr != nil {
		t.Fatalf("upload: %v", uploadErr)
	}
	if digest == "" {
		t.Fatal("upload returned no digest")
	}
	if count < 2 {
		t.Fatalf("only %d heartbeats completed during a 960ms upload", count)
	}

	// The control socket survives the transfer.
	finalCtx, cancelFinal := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelFinal()
	if err := conn.Write(finalCtx, websocket.MessageText, []byte(`{"type":"heartbeat"}`)); err != nil {
		t.Fatalf("write after upload: %v", err)
	}
	if _, _, err := conn.Read(finalCtx); err != nil {
		t.Fatalf("heartbeat after upload: %v", err)
	}
}
