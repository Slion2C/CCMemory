package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/devices"
	wire "agentrepo/internal/protocol/terminal"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/sqlite"
	"github.com/coder/websocket"
)

// demandDevices reports every paired device as demand-capable, which is what a
// current Runner advertises. Only List is overridden; every other method stays
// the real implementation.
type demandDevices struct{ DeviceService }

func (d demandDevices) List(ctx context.Context) ([]devices.Device, error) {
	list, err := d.DeviceService.List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].Capabilities.TerminalDemand = true
	}
	return list, nil
}

// readRelayFrame reads one frame on the Runner side of the relay.
func readRelayFrame(t *testing.T, c *websocket.Conn, within time.Duration) (websocket.MessageType, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	kind, data, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("relay frame: %v", err)
	}
	return kind, data
}

// connectOnlyLineage stores a real connect-only lineage so the relay sees the
// session policy a Runner would have stamped at creation. The policy field is a
// plain stored fact, so writing the state directly exercises the same read path
// the production relay uses.
func connectOnlyLineage(t *testing.T, srv *Server, st *sqlite.Store, id, deviceID, runtimeID string) {
	t.Helper()
	srv.Protocol = lineage.New(st, lineage.Options{})
	stamp := time.Now().UTC()
	state := lineage.State{
		ID: id, RepoKey: "local:" + id, HistoryHead: lineage.EmptyHead(),
		Runs: map[string]lineage.Run{}, Checkpoints: map[string]lineage.Checkpoint{}, IssuedClaims: map[string]lineage.Claim{},
		TransportPolicy: lineage.TransportPolicyConnectOnly, TransportPolicyVersion: lineage.TransportPolicyVersion,
		TransportPolicyUpdatedAt: &stamp,
	}
	if err := st.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		return tx.PutState(state)
	}); err != nil {
		t.Fatalf("store connect-only lineage: %v", err)
	}
	_ = deviceID
	_ = runtimeID
}

func TestRemoteRelayDemandFollowsViewerAndDropsBuffer(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	srv.Devices = demandDevices{srv.Devices}
	token := pairBlobDevice(t, srv, "dev_demand01", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)
	connectOnlyLineage(t, srv, st, "demand", "dev_demand01", "rt-dev_demand01")
	r := sessions.RunView{ID: "demand-run", DeviceID: "dev_demand01", RuntimeID: "rt-dev_demand01", NativeKey: "claude:demand"}
	e, err := srv.Executions.Apply(context.Background(), "demand", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	dial := func(path string, header http.Header) *websocket.Conn {
		t.Helper()
		c, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+path, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatalf("dial %s: %v (%v)", path, err, res)
		}
		return c
	}
	up := dial("/api/hub/executions/demand/relay", http.Header{"Authorization": []string{"Bearer " + token}})
	defer up.CloseNow()
	raw, _ := json.Marshal(claim)
	if err = up.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	// The ready frame must state the capability and the current subscription.
	kind, readyBytes := readRelayFrame(t, up, 3*time.Second)
	if kind != websocket.MessageText {
		t.Fatalf("ready kind = %v", kind)
	}
	ready, ok := wire.RelayReady(readyBytes)
	if !ok || !ready.Demand || ready.Active {
		t.Fatalf("ready frame = %s", readyBytes)
	}

	viewer := dial("/api/hub/executions/demand/terminal", headerCookie(admin))
	// First frame is the mode; the rest is size and replay metadata.
	readBrowserFrame(t, viewer)
	readBrowserFrame(t, viewer)
	readBrowserFrame(t, viewer)

	// The Hub must ask the Runner to start sending.
	kind, demandBytes := readRelayFrame(t, up, 3*time.Second)
	if kind != websocket.MessageText {
		t.Fatalf("demand kind = %v", kind)
	}
	if active, ok := wire.DemandActive(demandBytes); !ok || !active {
		t.Fatalf("first demand frame = %s", demandBytes)
	}

	// Output reaches the viewer while it is attached.
	if err = up.Write(context.Background(), websocket.MessageBinary, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if _, out := readBrowserFrame(t, viewer); string(out) != "one" {
		t.Fatalf("viewer output = %q", out)
	}

	// Closing the last viewer asks the Runner to stop.
	_ = viewer.CloseNow()
	kind, demandBytes = readRelayFrame(t, up, 3*time.Second)
	if kind != websocket.MessageText {
		t.Fatalf("demand kind = %v", kind)
	}
	if active, ok := wire.DemandActive(demandBytes); !ok || active {
		t.Fatalf("closing demand frame = %s", demandBytes)
	}

	// A later viewer must not inherit the dropped buffer: the Hub kept no content
	// without a watcher, and the replay marker reports the gap instead.
	second := dial("/api/hub/executions/demand/terminal", headerCookie(admin))
	defer second.CloseNow()
	readBrowserFrame(t, second)
	readBrowserFrame(t, second)
	_, replay := readBrowserFrame(t, second)
	var marker wire.ReplayFrame
	if json.Unmarshal(replay, &marker) != nil || marker.Bytes != 0 || marker.Dropped != int64(len("one")) {
		t.Fatalf("replay after idle = %s", replay)
	}
}

// A controller that declares itself remote-only pauses backups for exactly as
// long as it stays attached. The declaration travels as a query parameter because
// a browser cannot set a header on a WebSocket dial.
func TestRemoteControlActiveFollowsRemoteOnlyViewer(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_remoteonly", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)
	r := sessions.RunView{ID: "ro-run", DeviceID: "dev_remoteonly", RuntimeID: "rt-dev_remoteonly", NativeKey: "claude:ro"}
	e, err := srv.Executions.Apply(context.Background(), "ro", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	dial := func(path string, header http.Header) *websocket.Conn {
		t.Helper()
		c, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+path, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatalf("dial %s: %v (%v)", path, err, res)
		}
		return c
	}
	up := dial("/api/hub/executions/ro/relay", http.Header{"Authorization": []string{"Bearer " + token}})
	defer up.CloseNow()
	raw, _ := json.Marshal(claim)
	if err = up.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	readRelayFrame(t, up, 3*time.Second)

	if srv.RemoteControlActive("ro") {
		t.Fatal("an unauthenticated session already counts as remote-controlled")
	}
	// A plain desktop viewer must never pause the computer's backups.
	desktop := dial("/api/hub/executions/ro/terminal", headerCookie(admin))
	defer desktop.CloseNow()
	readBrowserFrame(t, desktop)
	if srv.RemoteControlActive("ro") {
		t.Fatal("a desktop viewer suppressed backups")
	}

	phone := dial("/api/hub/executions/ro/terminal?remoteOnly=1", headerCookie(admin))
	defer phone.CloseNow()
	readBrowserFrame(t, phone)
	deadline := time.Now().Add(3 * time.Second)
	for !srv.RemoteControlActive("ro") {
		if time.Now().After(deadline) {
			t.Fatal("a remote-only controller did not pause backups")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Closing the phone resumes backups even while the desktop stays attached.
	_ = phone.CloseNow()
	deadline = time.Now().Add(3 * time.Second)
	for srv.RemoteControlActive("ro") {
		if time.Now().After(deadline) {
			t.Fatal("closing the phone did not resume backups")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Blob uploads are the content path that does not pass through protocol actions,
// so the same attachment must be visible under the Runner's blob session key.
func TestRemoteControlPausedSessionTracksBlobIdentity(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_blobkey", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)
	r := sessions.RunView{ID: "bk-run", DeviceID: "dev_blobkey", RuntimeID: "rt-dev_blobkey", NativeKey: "claude:blob"}
	e, err := srv.Executions.Apply(context.Background(), "bk", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	dial := func(path string, header http.Header) *websocket.Conn {
		t.Helper()
		c, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+path, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatalf("dial %s: %v (%v)", path, err, res)
		}
		return c
	}
	up := dial("/api/hub/executions/bk/relay", http.Header{"Authorization": []string{"Bearer " + token}})
	defer up.CloseNow()
	raw, _ := json.Marshal(claim)
	if err = up.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	readRelayFrame(t, up, 3*time.Second)

	key := "device:dev_blobkey:claude:blob"
	if srv.RemoteControlPausedSession(key) {
		t.Fatal("an unattended session paused its blob uploads")
	}
	phone := dial("/api/hub/executions/bk/terminal?remoteOnly=1", headerCookie(admin))
	defer phone.CloseNow()
	readBrowserFrame(t, phone)
	deadline := time.Now().Add(3 * time.Second)
	for !srv.RemoteControlPausedSession(key) {
		if time.Now().After(deadline) {
			t.Fatal("a remote-only controller did not pause this session's blob uploads")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A different session keeps uploading.
	if srv.RemoteControlPausedSession("device:dev_blobkey:claude:other") {
		t.Fatal("the pause leaked to another session")
	}
}

func TestRemoteRelayKeepsStreamingForLegacyRunner(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	// No capability override: the paired device does not advertise demand gating.
	token := pairBlobDevice(t, srv, "dev_legacy01", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)
	// Even a connect-only session cannot gate a Runner that never advertised the
	// capability: an old Runner would treat the control frame as terminal input.
	connectOnlyLineage(t, srv, st, "legacy", "dev_legacy01", "rt-dev_legacy01")
	r := sessions.RunView{ID: "legacy-run", DeviceID: "dev_legacy01", RuntimeID: "rt-dev_legacy01", NativeKey: "claude:legacy"}
	e, err := srv.Executions.Apply(context.Background(), "legacy", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	dial := func(path string, header http.Header) *websocket.Conn {
		t.Helper()
		c, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+path, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatalf("dial %s: %v (%v)", path, err, res)
		}
		return c
	}
	up := dial("/api/hub/executions/legacy/relay", http.Header{"Authorization": []string{"Bearer " + token}})
	defer up.CloseNow()
	raw, _ := json.Marshal(claim)
	if err = up.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	_, readyBytes := readRelayFrame(t, up, 3*time.Second)
	ready, ok := wire.RelayReady(readyBytes)
	if !ok || ready.Demand {
		t.Fatalf("legacy ready frame = %s", readyBytes)
	}
	// Without a viewer the Hub still buffers what an old Runner sends, so a later
	// attach can replay it. Nothing is sent to the Runner: it would treat an
	// unknown control frame as terminal input.
	if err = up.Write(context.Background(), websocket.MessageBinary, []byte("legacy-out")); err != nil {
		t.Fatal(err)
	}
	// Give the relay a moment to consume the frame before attaching.
	deadline := time.Now().Add(2 * time.Second)
	for {
		srv.relayMu.Lock()
		rr := srv.relays["legacy"]
		buffered := rr != nil && len(rr.ring) > 0
		srv.relayMu.Unlock()
		if buffered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("legacy output was not buffered")
		}
		time.Sleep(5 * time.Millisecond)
	}
	viewer := dial("/api/hub/executions/legacy/terminal", headerCookie(admin))
	defer viewer.CloseNow()
	readBrowserFrame(t, viewer)
	readBrowserFrame(t, viewer)
	readBrowserFrame(t, viewer)
	if _, out := readBrowserFrame(t, viewer); string(out) != "legacy-out" {
		t.Fatalf("legacy replay = %q", out)
	}
}

// A sync session keeps its bounded replay window across a viewer refresh: an
// idle TUI emits nothing in the gap, so a dropped buffer would leave the new
// page with a blank terminal.
func TestRemoteRelaySyncSessionKeepsReplayAcrossRefresh(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	token := pairBlobDevice(t, srv, "dev_sync01", []string{"*"})
	control := dialRunner(t, srv, token)
	defer control.CloseNow()
	admin := loginAdmin(t, srv)
	r := sessions.RunView{ID: "sync-run", DeviceID: "dev_sync01", RuntimeID: "rt-dev_sync01", NativeKey: "claude:sync"}
	e, err := srv.Executions.Apply(context.Background(), "sync", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := e.Runs[r.ID].Claim(e.Key)
	if _, err = srv.Executions.Apply(context.Background(), e.Key, sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	dial := func(path string, header http.Header) *websocket.Conn {
		t.Helper()
		c, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+path, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatalf("dial %s: %v (%v)", path, err, res)
		}
		return c
	}
	up := dial("/api/hub/executions/sync/relay", http.Header{"Authorization": []string{"Bearer " + token}})
	defer up.CloseNow()
	raw, _ := json.Marshal(claim)
	if err = up.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	if _, readyBytes := readRelayFrame(t, up, 3*time.Second); len(readyBytes) == 0 {
		t.Fatal("missing ready frame")
	}

	first := dial("/api/hub/executions/sync/terminal", headerCookie(admin))
	if err = up.Write(context.Background(), websocket.MessageBinary, []byte("one")); err != nil {
		t.Fatal(err)
	}
	readBrowserFrame(t, first)
	readBrowserFrame(t, first)
	readBrowserFrame(t, first)
	if _, out := readBrowserFrame(t, first); string(out) != "one" {
		t.Fatalf("first viewer output = %q", out)
	}
	// Refresh: the viewer detaches, then a new one attaches with no new output.
	_ = first.CloseNow()
	time.Sleep(100 * time.Millisecond)
	second := dial("/api/hub/executions/sync/terminal", headerCookie(admin))
	defer second.CloseNow()
	readBrowserFrame(t, second)
	readBrowserFrame(t, second)
	_, replay := readBrowserFrame(t, second)
	var marker wire.ReplayFrame
	if json.Unmarshal(replay, &marker) != nil || marker.Bytes != len("one") {
		t.Fatalf("replay after refresh = %s", replay)
	}
	if _, out := readBrowserFrame(t, second); string(out) != "one" {
		t.Fatalf("second viewer replay = %q", out)
	}
}
