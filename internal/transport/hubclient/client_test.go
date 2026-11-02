package hubclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hubwire "agentrepo/internal/protocol/hub"
	. "agentrepo/internal/runner"

	"github.com/coder/websocket"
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
		var frame hubwire.RunnerFrame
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
		errCh <- (&Client{Transport: &ControlClient{HubURL: srv.URL}, DataDir: dir, CodexBin: filepath.Join(dir, "missing-codex"), ClaudeBin: filepath.Join(dir, "missing-claude"), Heartbeat: time.Hour}).Run(ctx, nil)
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

func TestRevokedTokenRedeemsNewPairingCode(t *testing.T) {
	const (
		deviceID = "dev_repair000000000000000000001"
		oldToken = "ard_old"
		newToken = "ard_new"
		pairCode = "arp_new"
	)
	var pairs atomic.Int32
	var pairedID string
	var mu sync.Mutex
	ready := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/hub/devices/pair", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		var req hubwire.PairRequest
		if json.Unmarshal(body, &req) != nil || req.Token != pairCode || req.DeviceID != deviceID {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		pairs.Add(1)
		mu.Lock()
		pairedID = req.DeviceID
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"deviceToken": newToken})
	})
	mux.HandleFunc("/api/hub/runner/ws", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+newToken {
			http.Error(w, "revoked", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var frame hubwire.RunnerFrame
		if json.Unmarshal(data, &frame) != nil || frame.DeviceID != deviceID || frame.RuntimeID == "" {
			return
		}
		ack, _ := json.Marshal(map[string]string{"type": "hello"})
		if conn.Write(r.Context(), websocket.MessageText, ack) != nil {
			return
		}
		select {
		case <-ready:
		default:
			close(ready)
		}
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	if err := Save(dir, Identity{DeviceID: deviceID, Token: oldToken}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- (&Client{
			Transport: &ControlClient{HubURL: srv.URL}, DataDir: dir, CodexBin: filepath.Join(dir, "missing-codex"), ClaudeBin: filepath.Join(dir, "missing-claude"), PairToken: pairCode, Heartbeat: time.Hour,
		}).Run(ctx, nil)
	}()
	select {
	case <-ready:
	case err := <-errCh:
		t.Fatalf("runner stopped before repair: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("revoked runner did not redeem the new pairing code")
	}
	cancel()
	select {
	case <-errCh:
	case <-time.After(2 * time.Second):
		t.Fatal("client did not stop")
	}
	if pairs.Load() != 1 {
		t.Fatalf("pair calls = %d", pairs.Load())
	}
	mu.Lock()
	gotID := pairedID
	mu.Unlock()
	if gotID != deviceID {
		t.Fatalf("paired device = %s", gotID)
	}
	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.DeviceID != deviceID || loaded.Token != newToken {
		t.Fatalf("saved identity = %+v", loaded)
	}
}
