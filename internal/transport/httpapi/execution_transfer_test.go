package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/content"
	"agentrepo/internal/protocol/hub"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/contentfs"
	"github.com/coder/websocket"
)

func TestHandoffRequiresDurableHistoryAndSnapshotThenFencesOldOwner(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	srv, st, cleanup := newHistoryServer(t, dir)
	defer cleanup()
	srv.Executions = sessions.NewExecutions(st)
	srv.Blobs = content.NewBlobs(st, contentfs.New(dir))
	srv.StateEngine = agents.StateEngine()
	admin := loginAdmin(t, srv)
	key := sessions.Key("claude", authIDA)
	home := t.TempDir()
	cwd := t.TempDir()
	file := filepath.Join(home, "projects", claude.EncodeProjectDir(cwd), authIDA+".jsonl")
	os.MkdirAll(filepath.Dir(file), 0700)
	record := mustJSON(t, map[string]any{"type": "user", "sessionId": authIDA, "cwd": cwd, "version": "2.1.316", "message": map[string]any{"role": "user", "content": "final history"}}) + "\n"
	if err := os.WriteFile(file, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	item := sessions.Session{Key: key, ID: authIDA, Agent: "claude", CWD: cwd, Project: cwd, Home: home, File: file}
	exchange := func(conn *websocket.Conn, frame hub.RunnerFrame) hub.RunnerFrame {
		t.Helper()
		raw, _ := json.Marshal(frame)
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := conn.Write(c, websocket.MessageText, raw); err != nil {
			t.Fatal(err)
		}
		_, body, err := conn.Read(c)
		if err != nil {
			t.Fatal(err)
		}
		var out hub.RunnerFrame
		if err = json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	tokens := map[string]string{}
	conns := map[string]*websocket.Conn{}
	for _, id := range []string{"dev_ownera001", "dev_ownerb001"} {
		tokens[id] = pairBlobDevice(t, srv, id, []string{"*"})
		conns[id] = dialRunner(t, srv, tokens[id])
		defer conns[id].CloseNow()
		exchange(conns[id], hub.RunnerFrame{Type: "hello", RuntimeID: "rt-" + id})
		exchange(conns[id], hub.RunnerFrame{Type: "workspaces", Sessions: []sessions.Session{item}, Workspaces: []sessions.RepoWorkspace{{CWD: cwd, WorktreeRoot: cwd}}})
	}
	call := func(token string, q sessions.ExecutionRequest, want int) sessions.Execution {
		t.Helper()
		header := http.Header{}
		origin := ""
		if token == "" {
			header = headerCookie(admin)
			origin = "http://127.0.0.1:7433"
		}
		got := hubCall(t, srv, "POST", "/api/hub/executions/platform", token, mustJSON(t, q), origin, header)
		if got.Code != want {
			t.Fatalf("%s: %d %s", q.Action, got.Code, got.Body.String())
		}
		var e sessions.Execution
		if want == 200 {
			json.Unmarshal(got.Body.Bytes(), &e)
		}
		return e
	}
	a := sessions.Run{ID: "run-a", DeviceID: "dev_ownera001", RuntimeID: "rt-dev_ownera001", NativeKey: key}
	b := sessions.Run{ID: "run-b", DeviceID: "dev_ownerb001", RuntimeID: "rt-dev_ownerb001", NativeKey: key}
	e := call("", sessions.ExecutionRequest{Action: "start", Run: a}, 200)
	claim := e.Runs[a.ID].Claim(e.Key)
	call(tokens[a.DeviceID], sessions.ExecutionRequest{Action: "running", Claim: claim}, 200)
	// Concurrent competing handoffs have exactly one winner.
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for _, id := range []string{"handoff-1", "handoff-2"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			raw, _ := json.Marshal(sessions.ExecutionRequest{Action: "handoff", HandoffID: id, Run: b})
			got := hubCall(t, srv, "POST", "/api/hub/executions/platform", "", string(raw), "http://127.0.0.1:7433", headerCookie(admin))
			codes <- got.Code
		}(id)
	}
	wg.Wait()
	close(codes)
	wins := 0
	for code := range codes {
		if code == 200 {
			wins++
		} else if code != 409 {
			t.Fatalf("handoff status %d", code)
		}
	}
	if wins != 1 {
		t.Fatalf("winners %d", wins)
	}
	e, err := srv.Executions.Get(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	handoff := e.ActiveHandoff
	call("", sessions.ExecutionRequest{Action: "activate", HandoffID: handoff}, 409)
	uploaded, err := agents.StateEngine().Export(ctx, item, func(ctx context.Context, path, kind string) (string, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		sha := blobSHAOf(raw)
		state := blobInit(t, srv, tokens[a.DeviceID], map[string]any{"sha256": sha, "size": len(raw), "project": cwd, "sessionKey": "device:" + a.DeviceID + ":" + key, "kind": kind})
		if !state.Deduplicated {
			if got := blobPutPart(t, srv, tokens[a.DeviceID], state.UploadID, 1, raw); got.Code != 200 {
				t.Fatalf("part %d %s", got.Code, got.Body.String())
			}
			if got := blobComplete(t, srv, tokens[a.DeviceID], state.UploadID); got.Code != 200 {
				t.Fatalf("complete %d %s", got.Code, got.Body.String())
			}
		}
		return sha, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := uint32(0)
	proof := &sessions.StopEvidence{Supervisor: "windows-job", ActiveProcesses: &zero, InputClosed: true, HistoryHead: "head", HistoryOffset: int64(len(record)), ManifestSHA256: uploaded.ManifestSHA256}
	stop := sessions.ExecutionRequest{Action: "stopped", Claim: claim, HandoffID: handoff, Evidence: proof}
	call(tokens[a.DeviceID], stop, 409) // CAS exists, but final history has not committed.
	ack := exchange(conns[a.DeviceID], hub.RunnerFrame{Type: "history_batch", RunClaim: &claim, SessionKey: key, FileHeadHash: "head", EndOffset: int64(len(record)), Messages: []sessions.SyncedMessage{{LineEndOffset: int64(len(record)), Text: "final history", Role: "user"}}})
	if ack.Type != "history_ack" {
		t.Fatalf("history ack: %+v", ack)
	}
	active := uint32(1)
	proof.ActiveProcesses = &active
	call(tokens[a.DeviceID], stop, 409)
	proof.ActiveProcesses = &zero
	ready := call(tokens[a.DeviceID], stop, 200)
	call(tokens[a.DeviceID], stop, 200) // Lost response: identical stop is safe to replay.
	if ready.OwnerVersion != 1 || ready.Handoffs[handoff].State != "ready" {
		t.Fatalf("premature owner transfer: %+v", ready)
	}
	if err = srv.Executions.Recover(ctx, "", ""); err != nil {
		t.Fatal(err)
	} // Durable stop survives Hub restart.
	moved := call("", sessions.ExecutionRequest{Action: "activate", HandoffID: handoff}, 200)
	again := call("", sessions.ExecutionRequest{Action: "activate", HandoffID: handoff}, 200)
	if moved.OwnerVersion != 2 || again.OwnerVersion != 2 || moved.CurrentRun != "run-b" {
		t.Fatalf("activation replay: %+v %+v", moved, again)
	}
	call(tokens[a.DeviceID], sessions.ExecutionRequest{Action: "running", Claim: claim}, 409)
	fenced := exchange(conns[a.DeviceID], hub.RunnerFrame{Type: "history_batch", RunClaim: &claim, SessionKey: key, FileHeadHash: "head", EndOffset: int64(len(record))})
	if fenced.Type != "fenced" {
		t.Fatalf("old owner not instructed to stop: %+v", fenced)
	}
	bClaim := moved.Runs[b.ID].Claim(moved.Key)
	call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "running", Claim: bClaim}, 200)
	// A delayed disconnect from A cannot revoke B's ownership.
	if err = srv.Executions.Recover(ctx, a.DeviceID, ""); err != nil {
		t.Fatal(err)
	}
	final, err := srv.Executions.Get(ctx, "platform")
	if err != nil || final.Runs[b.ID].State != sessions.RunRunning {
		t.Fatalf("target lost ownership: %+v %v", final, err)
	}
}
