package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/local"
	"agentrepo/internal/service/hub"
)

func TestSSEStreamAndLastEventIDCatchup(t *testing.T) {
	testRemoteHistoryBatch(t)
}

func TestOfflineDeviceHistoryReadable(t *testing.T) {
	testRemoteHistoryBatch(t)
}

func testRemoteHistoryBatch(t *testing.T) {
	data := t.TempDir()
	svc, err := hub.OpenHub(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	srv := &Server{Hub: svc, Auth: svc.Authenticator(), Devices: svc.DeviceHub(), AllowedHosts: Hosts("7433")}
	projectA := filepath.Join(t.TempDir(), "remote-repo")
	rawKey := local.Key("codex", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	ctx := context.Background()
	pairing, err := srv.Devices.CreatePairing(ctx, "remote", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev_histremote01"
	token, err := srv.Devices.Pair(ctx, model.PairRequest{Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt_histremote01", Name: "remote"})
	if err != nil {
		t.Fatal(err)
	}
	conn := dialRunner(t, srv, token)
	send := func(frame model.RunnerFrame) {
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
	send(model.RunnerFrame{Type: "hello", DeviceID: deviceID, RuntimeID: "rt_histremote01"})
	send(model.RunnerFrame{Type: "workspaces", Sessions: []model.Session{{Key: rawKey, ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Agent: "codex", Title: "remote", CWD: projectA, Project: projectA}}, Workspaces: []model.RepoWorkspace{{CWD: projectA, WorktreeRoot: projectA}}})
	send(model.RunnerFrame{Type: "history_batch", SessionKey: rawKey, RepoKey: "forged:runner", FileHeadHash: "head", EndOffset: 42, SyncedRecords: 1, Messages: []model.SyncedMessage{{LineOffset: 0, LineEndOffset: 42, MsgIndex: 0, Role: "user", Kind: "message", Text: "已保存"}}})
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
	var history model.History
	if err := json.Unmarshal(page.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if history.SyncState == nil || history.SyncState.CommittedOffset != 42 || !history.SyncState.DeviceOnline {
		t.Fatalf("sync state = %+v", history.SyncState)
	}
	_ = conn.CloseNow()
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
	svc, err := hub.OpenHub(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	srv := &Server{Hub: svc, Auth: svc.Authenticator(), Devices: svc.DeviceHub(), AllowedHosts: Hosts("7433")}
	project := filepath.Join(t.TempDir(), "remote-repo")
	rawKey := local.Key("codex", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	ctx := context.Background()
	pairing, err := srv.Devices.CreatePairing(ctx, "remote", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev_histlimit01"
	token, err := srv.Devices.Pair(ctx, model.PairRequest{Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt_histlimit01", Name: "remote"})
	if err != nil {
		t.Fatal(err)
	}
	conn := dialRunner(t, srv, token)
	send := func(frame model.RunnerFrame) {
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
	send(model.RunnerFrame{Type: "hello", DeviceID: deviceID, RuntimeID: "rt_histlimit01"})
	send(model.RunnerFrame{Type: "workspaces", Sessions: []model.Session{{Key: rawKey, ID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", Agent: "codex", Title: "remote", CWD: project, Project: project}}, Workspaces: []model.RepoWorkspace{{CWD: project, WorktreeRoot: project}}})
	oversized := model.RunnerFrame{Type: "history_batch", SessionKey: rawKey, FileHeadHash: "head", EndOffset: 1, SyncedRecords: 1, Messages: []model.SyncedMessage{{LineOffset: 0, LineEndOffset: 1, MsgIndex: 0, Role: "user", Kind: "message", Text: strings.Repeat("x", hub.MaxHistoryBatchBytes+1)}}}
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
	var history model.History
	if err := json.Unmarshal(page.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if len(history.Messages) != 0 || history.SyncState == nil || history.SyncState.CommittedOffset != 0 || history.SyncState.SyncedRecords != 0 {
		t.Fatalf("rejected batch advanced history: %+v", history)
	}
}
