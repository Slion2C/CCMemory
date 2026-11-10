package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/auth"
	"agentrepo/internal/catalog"
	"agentrepo/internal/devices"
	hubwire "agentrepo/internal/protocol/hub"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/storage/sqlite"
)

func TestSSEStreamAndLastEventIDCatchup(t *testing.T) {
	testRemoteHistoryBatch(t)
}

func TestOfflineDeviceHistoryReadable(t *testing.T) {
	testRemoteHistoryBatch(t)
}

func testRemoteHistoryBatch(t *testing.T) {
	data := t.TempDir()
	srv, _, cleanup := newHistoryServer(t, data)
	defer cleanup()
	projectA := filepath.Join(t.TempDir(), "remote-repo")
	rawKey := sessions.Key("codex", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	ctx := context.Background()
	pairing, err := srv.Devices.CreatePairing(ctx, "remote", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev_histremote01"
	token, err := srv.Devices.Pair(ctx, devices.PairInput{Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt_histremote01", Name: "remote"})
	if err != nil {
		t.Fatal(err)
	}
	disconnected := make(chan struct{})
	srv.afterRunner = func() { close(disconnected) }
	conn := dialRunner(t, srv, token)
	send := func(frame hubwire.RunnerFrame) {
		t.Helper()
		body, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
			t.Fatal(err)
		}
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, _, err = conn.Read(readCtx)
		if err != nil {
			t.Fatal(err)
		}
	}
	send(hubwire.RunnerFrame{Type: "hello", DeviceID: deviceID, RuntimeID: "rt_histremote01"})
	send(hubwire.RunnerFrame{Type: "workspaces", Sessions: []sessions.Session{{Key: rawKey, ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Agent: "codex", Title: "remote", CWD: projectA, Project: projectA}}, Workspaces: []sessions.RepoWorkspace{{CWD: projectA, WorktreeRoot: projectA}}})
	send(hubwire.RunnerFrame{Type: "history_batch", SessionKey: rawKey, RepoKey: "forged:runner", FileHeadHash: "head", EndOffset: 42, SyncedRecords: 1, Messages: []sessions.SyncedMessage{{LineOffset: 0, LineEndOffset: 42, MsgIndex: 0, Role: "user", Kind: "message", Text: "已保存"}}})
	remoteKey := "device:" + deviceID + ":" + rawKey
	admin := loginAdmin(t, srv)
	eventHeader := headerCookie(admin)
	eventHeader.Set("Last-Event-ID", "0")
	events := hubCall(t, srv, http.MethodGet, "/api/events?once=1", "", "", "", eventHeader)
	if events.Code != http.StatusOK || !strings.Contains(events.Body.String(), "history_appended") {
		t.Fatalf("event catchup = %d %s", events.Code, events.Body.String())
	}
	first := hubCall(t, srv, http.MethodGet, "/api/events?once=1", "", "", "", headerCookie(admin))
	if first.Code != http.StatusOK || strings.Contains(first.Body.String(), "history_appended") || first.Body.Len() != 0 {
		t.Fatalf("uncursored SSE replayed existing events = %d %s", first.Code, first.Body.String())
	}
	issued := hubCall(t, srv, http.MethodPost, "/api/auth/tokens", "", `{"label":"scoped","allowedRepos":["git:host/other"]}`, "http://127.0.0.1:7433", headerCookie(admin))
	if issued.Code != http.StatusOK {
		t.Fatalf("issue scoped = %d %s", issued.Code, issued.Body.String())
	}
	var scopedToken struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &scopedToken); err != nil {
		t.Fatal(err)
	}
	filtered := hubCall(t, srv, http.MethodGet, "/api/events?lastEventId=0&once=1", scopedToken.Token, "", "", nil)
	if filtered.Code != http.StatusOK || strings.Contains(filtered.Body.String(), "history_appended") || strings.Contains(filtered.Body.String(), "已保存") {
		t.Fatalf("filtered event = %d %s", filtered.Code, filtered.Body.String())
	}
	page := hubCall(t, srv, http.MethodGet, "/api/sessions/"+remoteKey+"/history", "", "", "", headerCookie(admin))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "已保存") {
		t.Fatalf("history = %d %s", page.Code, page.Body.String())
	}
	var history sessions.History
	if err := json.Unmarshal(page.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if history.SyncState == nil || history.SyncState.CommittedOffset != 42 || !history.SyncState.DeviceOnline {
		t.Fatalf("sync state = %+v", history.SyncState)
	}
	_ = conn.CloseNow()
	// Closing the client socket is not an acknowledgement that the Hub has
	// unregistered it. Wait for that event before asserting offline history.
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("Hub did not finish unregistering the disconnected Runner")
	}
	page = hubCall(t, srv, http.MethodGet, "/api/sessions/"+remoteKey+"/history", "", "", "", headerCookie(admin))
	if page.Code != http.StatusOK {
		t.Fatalf("offline history = %d %s", page.Code, page.Body.String())
	}
	if err := json.Unmarshal(page.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if history.SyncState == nil || history.SyncState.DeviceOnline {
		t.Fatalf("offline sync state = %+v", history.SyncState)
	}
}

func TestHistoryBatchLimitsRejectFrameWithoutAdvancingCursor(t *testing.T) {
	data := t.TempDir()
	srv, _, cleanup := newHistoryServer(t, data)
	defer cleanup()
	project := filepath.Join(t.TempDir(), "remote-repo")
	rawKey := sessions.Key("codex", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	ctx := context.Background()
	pairing, err := srv.Devices.CreatePairing(ctx, "remote", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev_histlimit01"
	token, err := srv.Devices.Pair(ctx, devices.PairInput{Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt_histlimit01", Name: "remote"})
	if err != nil {
		t.Fatal(err)
	}
	conn := dialRunner(t, srv, token)
	send := func(frame hubwire.RunnerFrame) {
		t.Helper()
		body, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
			t.Fatal(err)
		}
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, _, err := conn.Read(readCtx); err != nil {
			t.Fatal(err)
		}
	}
	send(hubwire.RunnerFrame{Type: "hello", DeviceID: deviceID, RuntimeID: "rt_histlimit01"})
	send(hubwire.RunnerFrame{Type: "workspaces", Sessions: []sessions.Session{{Key: rawKey, ID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", Agent: "codex", Title: "remote", CWD: project, Project: project}}, Workspaces: []sessions.RepoWorkspace{{CWD: project, WorktreeRoot: project}}})
	oversized := hubwire.RunnerFrame{Type: "history_batch", SessionKey: rawKey, FileHeadHash: "head", EndOffset: 1, SyncedRecords: 1, Messages: []sessions.SyncedMessage{{LineOffset: 0, LineEndOffset: 1, MsgIndex: 0, Role: "user", Kind: "message", Text: strings.Repeat("x", sessions.MaxHistoryBatchBytes+1)}}}
	body, err := json.Marshal(oversized)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, readData, err := conn.Read(readCtx)
	if err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := json.Unmarshal(readData, &reply); err != nil || reply["type"] != "error" {
		t.Fatalf("oversized history response = %s", readData)
	}
	page := hubCall(t, srv, http.MethodGet, "/api/sessions/device:"+deviceID+":"+rawKey+"/history", "", "", "", headerCookie(loginAdmin(t, srv)))
	if page.Code != http.StatusOK {
		t.Fatalf("history after rejected batch = %d %s", page.Code, page.Body.String())
	}
	var history sessions.History
	if err := json.Unmarshal(page.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if len(history.Messages) != 0 || history.SyncState == nil || history.SyncState.CommittedOffset != 0 || history.SyncState.SyncedRecords != 0 {
		t.Fatalf("rejected batch advanced history: %+v", history)
	}
}

func newHistoryServer(t *testing.T, data string) (*Server, *sqlite.Store, func()) {
	t.Helper()
	path := filepath.Join(data, "hub", "agentrepo.db")
	st, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	dev := devices.NewDevices(st, nil)
	source := sqlite.Source{Store: st, DeviceID: st.DeviceID()}
	support := sessions.RepositorySupport{Online: func(id string) bool { return dev != nil && dev.Online(id) }}
	svc := catalog.New(st, source, sessionfs.HistoryReader{Adapters: agentcatalog.Default().Transcripts()}, st.DeviceID(), sessionfs.LegacyAnnotations{File: filepath.Join(data, "metadata.json")}, support)
	authn := auth.NewAuthenticator(st, "admin-pass")
	srv := &Server{Sessions: svc, Auth: authn, Devices: dev, Events: svc, AllowedHosts: Hosts("7433")}
	cleanup := func() { srv.BeginShutdown(); srv.WaitRunners(); srv.WaitHandlers(); _ = st.Close() }
	return srv, st, cleanup
}
