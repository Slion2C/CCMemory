package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
	testHandoff(t, false)
}

func TestGuidedHandoffPreflightAndOfflineSourceRetry(t *testing.T) {
	testHandoff(t, true)
}

func testHandoff(t *testing.T, guided bool) {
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
	call := func(token string, q sessions.ExecutionRequest, want int) sessions.ExecutionView {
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
		var e sessions.ExecutionView
		if want == 200 {
			json.Unmarshal(got.Body.Bytes(), &e)
		}
		return e
	}
	a := sessions.RunView{ID: "run-a", DeviceID: "dev_ownera001", RuntimeID: "rt-dev_ownera001", NativeKey: key}
	b := sessions.RunView{ID: "run-b", DeviceID: "dev_ownerb001", RuntimeID: "rt-dev_ownerb001", NativeKey: key}
	e := call("", sessions.ExecutionRequest{Action: "start", Run: a}, 200)
	claim := e.Runs[a.ID].Claim(e.Key)
	call(tokens[a.DeviceID], sessions.ExecutionRequest{Action: "running", Claim: claim}, 200)
	// Concurrent competing handoffs have exactly one winner.
	if !guided {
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
	} else {
		call("", sessions.ExecutionRequest{Action: "prepare", HandoffID: "guided", Run: b, TargetCWD: "C:/target"}, 200)
	}
	e, err := srv.Executions.Get(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	handoff := e.ActiveHandoff
	if guided {
		handoff = "guided"
	}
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
	if guided {
		sourceWorkspace := sessions.RepoWorkspace{CWD: cwd, RepoKey: "git:example/repo", IsGit: true, Clean: true, StatusKnown: true, HeadSHA: strings.Repeat("a", 40)}
		targetWorkspace := sourceWorkspace
		targetWorkspace.CWD = "C:/target"
		report := func(actor sessions.RunView, phase string, attempt int, w sessions.RepoWorkspace, problem string) sessions.ExecutionView {
			return call(tokens[actor.DeviceID], sessions.ExecutionRequest{Action: "transfer_report", Claim: actor.Claim("platform"), Report: &sessions.TransferReport{Phase: phase, Attempt: attempt, Workspace: w, ManifestSHA: uploaded.ManifestSHA256, Error: problem}}, 200)
		}
		a = e.Runs[a.ID]
		report(a, "source", 1, sourceWorkspace, "")
		dirty := targetWorkspace
		dirty.Clean = false
		blocked := report(b, "target", 1, dirty, "")
		if blocked.Runs[a.ID].State != sessions.RunRunning || blocked.OwnerVersion != 1 || blocked.Transfer.Phase != "failed" {
			t.Fatal("dirty preflight stopped source")
		}
		call("", sessions.ExecutionRequest{Action: "retry", HandoffID: handoff}, 200)
		report(a, "source", 2, sourceWorkspace, "")
		mismatch := targetWorkspace
		mismatch.HeadSHA = strings.Repeat("b", 40)
		blocked = report(b, "target", 2, mismatch, "")
		if blocked.Runs[a.ID].State != sessions.RunRunning || blocked.Transfer.Phase != "failed" {
			t.Fatal("mismatched commit stopped source")
		}
		call("", sessions.ExecutionRequest{Action: "retry", HandoffID: handoff}, 200)
		report(a, "source", 3, sourceWorkspace, "")
		report(b, "target", 3, targetWorkspace, "")
		queued := call("", sessions.ExecutionRequest{Action: "queue_input", InputID: "queued25", InputText: "continue\r"}, 200)
		if len(queued.Inputs) != 1 || queued.Inputs[0].State != "queued" {
			t.Fatal("handoff input not retained")
		}
		call(tokens[a.DeviceID], sessions.ExecutionRequest{Action: "reserve_input", Claim: claim, InputID: "queued25"}, 409)
	}
	zero := uint32(0)
	proof := &sessions.StopBundleView{Supervisor: "windows-job", ActiveProcesses: &zero, InputClosed: true, HistoryHead: "head", HistoryOffset: int64(len(record)), ManifestSHA256: uploaded.ManifestSHA256}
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
	if !guided {
		if err = srv.Executions.Recover(ctx, "", ""); err != nil {
			t.Fatal(err)
		}
	} // Durable stop survives Hub restart.
	var moved, again sessions.ExecutionView
	if guided {
		conns[a.DeviceID].CloseNow()
		report := func(phase string, attempt int, problem string) sessions.ExecutionView {
			return call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "transfer_report", Claim: b.Claim("platform"), Report: &sessions.TransferReport{Phase: phase, Attempt: attempt, Error: problem, Workspace: sessions.RepoWorkspace{CWD: "C:/target", RepoKey: "git:example/repo", IsGit: true, Clean: true, StatusKnown: true, HeadSHA: strings.Repeat("a", 40)}}}, 200)
		}
		failed := report("importing", 3, "目标文件被占用")
		if failed.Runs[a.ID].State != sessions.RunStopped || failed.Handoffs[handoff].Evidence == nil {
			t.Fatal("restore failure lost durable stop")
		}
		call("", sessions.ExecutionRequest{Action: "retry", HandoffID: handoff}, 200)
		report("target", 4, "")
		moved = report("importing", 4, "")
		again = moved
	} else {
		moved = call("", sessions.ExecutionRequest{Action: "activate", HandoffID: handoff}, 200)
		again = call("", sessions.ExecutionRequest{Action: "activate", HandoffID: handoff}, 200)
	}
	if moved.OwnerVersion != 2 || again.OwnerVersion != 2 || moved.CurrentRun != "run-b" {
		t.Fatalf("activation replay: %+v %+v", moved, again)
	}
	if guided {
		failed := call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "start_failed", Claim: moved.Runs[b.ID].Claim(moved.Key), FailureStopped: true, Report: &sessions.TransferReport{Error: "Agent 启动失败，进程树已停止"}}, 200)
		if failed.Runs[b.ID].State != sessions.RunStopped || failed.Handoffs[handoff].Evidence == nil {
			t.Fatal("start failure lost snapshot")
		}
		b.ID = "run-b-retry"
		call("", sessions.ExecutionRequest{Action: "retry", HandoffID: handoff, Run: b}, 200)
		for _, phase := range []string{"target", "importing"} {
			moved = call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "transfer_report", Claim: b.Claim("platform"), Report: &sessions.TransferReport{Phase: phase, Attempt: 5, Workspace: sessions.RepoWorkspace{CWD: "C:/target", RepoKey: "git:example/repo", IsGit: true, Clean: true, StatusKnown: true, HeadSHA: strings.Repeat("a", 40)}}}, 200)
		}
		if moved.OwnerVersion != 3 {
			t.Fatal("retry reused consumed start version")
		}
		call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "start_failed", Claim: moved.Runs[b.ID].Claim(moved.Key), FailureStopped: true, Report: &sessions.TransferReport{Error: "未创建进程"}}, 200)
		// A user may also choose a fresh recovery operation using the saved
		// source package, even after a consumed target start permit and A offline.
		b.ID = "run-b-fresh"
		fresh := call("", sessions.ExecutionRequest{Action: "prepare", HandoffID: "fresh-offline-recovery", Run: b, TargetCWD: "C:/target"}, 200)
		if fresh.Transfer.Phase != "target" || fresh.Transfer.Source.DeviceID != a.DeviceID || fresh.CurrentRun != a.ID {
			t.Fatal("offline recovery lost the original snapshot owner")
		}
		res := hubCall(t, srv, http.MethodGet, "/api/hub/executions/platform/package/"+fresh.Transfer.PreviewSHA, tokens[b.DeviceID], "", "", nil)
		if res.Code != 200 {
			t.Fatalf("saved source package inaccessible: %d %s", res.Code, res.Body.String())
		}
		for _, phase := range []string{"target", "importing"} {
			moved = call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "transfer_report", Claim: b.Claim("platform"), Report: &sessions.TransferReport{Phase: phase, Attempt: 1, Workspace: sessions.RepoWorkspace{CWD: "C:/target", RepoKey: "git:example/repo", IsGit: true, Clean: true, StatusKnown: true, HeadSHA: strings.Repeat("a", 40)}}}, 200)
		}
	}
	call(tokens[a.DeviceID], sessions.ExecutionRequest{Action: "running", Claim: claim}, 409)
	if !guided {
		fenced := exchange(conns[a.DeviceID], hub.RunnerFrame{Type: "history_batch", RunClaim: &claim, SessionKey: key, FileHeadHash: "head", EndOffset: int64(len(record))})
		if fenced.Type != "fenced" {
			t.Fatalf("old owner not instructed to stop: %+v", fenced)
		}
	}
	bClaim := moved.Runs[b.ID].Claim(moved.Key)
	call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "running", Claim: bClaim}, 200)
	if guided {
		reserved := call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "reserve_input", Claim: bClaim, InputID: "queued25"}, 200)
		if reserved.Inputs[0].RunID != b.ID {
			t.Fatal("queued input assigned to wrong run")
		}
		call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "ack_input", Claim: bClaim, InputID: "queued25"}, 200)
		acked := call(tokens[b.DeviceID], sessions.ExecutionRequest{Action: "ack_input", Claim: bClaim, InputID: "queued25"}, 200)
		if acked.Inputs[0].State != "delivered" {
			t.Fatal("queued input not acknowledged")
		}
	}
	// A delayed disconnect from A cannot revoke B's ownership.
	if err = srv.Executions.Recover(ctx, a.DeviceID, ""); err != nil {
		t.Fatal(err)
	}
	final, err := srv.Executions.Get(ctx, "platform")
	if err != nil || final.Runs[b.ID].State != sessions.RunRunning {
		t.Fatalf("target lost ownership: %+v %v", final, err)
	}
}
