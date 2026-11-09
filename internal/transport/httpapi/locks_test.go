package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	terminal "agentrepo/internal/terminal"
	"agentrepo/internal/testsupport"

	"github.com/gofrs/flock"
)

func launchSpecPath(dataDir, id string) string {
	return filepath.Join(dataDir, "launches", id+".json")
}

func launchStatePath(dataDir, id string) string {
	return filepath.Join(dataDir, "launches", id+".state")
}

func writeTerminalState(t *testing.T, dataDir, id, key, status string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dataDir, "launches"), 0o700); err != nil {
		t.Fatal(err)
	}
	state := terminal.State{
		ID: id, Key: key, Agent: "codex", CWD: t.TempDir(),
		Status: status, Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launchStatePath(dataDir, id), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func postOpen(handler http.Handler, key string) *httptest.ResponseRecorder {
	request := httptest.NewRequest("POST", "/api/sessions/"+key+"/open", strings.NewReader("{}"))
	request.Host = "127.0.0.1:7433"
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// TestConcurrentOpenYieldsOneLaunchAndConflictCarriesID is ticket #12's API race
// proof: twenty simultaneous opens produce one 200 and nineteen 409s that all
// name the winner's launch, so the UI can offer "查看实时终端".
func TestConcurrentOpenYieldsOneLaunchAndConflictCarriesID(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	writeCodexTranscript(t, codexHome, cwd)
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	s, manager := testTerminalServer(t, catalog, t.TempDir())
	var opens int32
	manager.Open = func(string, string) error {
		atomic.AddInt32(&opens, 1)
		return nil
	}
	handler := s.Handler()
	key := sessions.Key("codex", testID)

	const calls = 20
	codes := make([]int, calls)
	responses := make([]*httptest.ResponseRecorder, calls)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			recorder := postOpen(handler, key)
			codes[index] = recorder.Code
			responses[index] = recorder
		}(i)
	}
	close(start)
	wg.Wait()

	successes, conflicts := 0, 0
	winner := ""
	for i, code := range codes {
		if code != http.StatusOK {
			continue
		}
		successes++
		var launch terminal.Launch
		if err := json.Unmarshal(responses[i].Body.Bytes(), &launch); err != nil {
			t.Fatal(err)
		}
		winner = launch.ID
	}
	for i, code := range codes {
		switch code {
		case http.StatusOK:
		case http.StatusConflict:
			conflicts++
			var body map[string]any
			if err := json.Unmarshal(responses[i].Body.Bytes(), &body); err != nil {
				t.Fatalf("conflict body is not JSON: %s", responses[i].Body.String())
			}
			message, _ := body["error"].(string)
			if !strings.Contains(message, "已在") {
				t.Fatalf("conflict error = %q", message)
			}
			if body["launchId"] == nil {
				t.Fatalf("409 body lacks launchId: %s", responses[i].Body.String())
			}
			if body["launchId"] != winner {
				t.Fatalf("conflict launchId = %v, want %q", body["launchId"], winner)
			}
			if body["status"] != terminal.StatusOpening {
				t.Fatalf("conflict status = %v", body["status"])
			}
		default:
			t.Fatalf("unexpected status %d: %s", code, responses[i].Body.String())
		}
	}
	if successes != 1 || conflicts != calls-1 {
		t.Fatalf("successes=%d conflicts=%d", successes, conflicts)
	}
	if winner == "" {
		t.Fatal("no winning launch ID")
	}
	if got := atomic.LoadInt32(&opens); got != 1 {
		t.Fatalf("worker opens = %d, want 1", got)
	}
	if states := manager.States(); len(states) != 1 {
		t.Fatalf("launch records = %+v, want one", states)
	}
}

// TestAcknowledgeClearsUnknownAndReopensSession covers the user-facing unknown
// escape hatch: confirm the old terminal is gone, then open again.
func TestAcknowledgeClearsUnknownAndReopensSession(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	writeCodexTranscript(t, codexHome, cwd)
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	dataDir := t.TempDir()
	s, manager := testTerminalServer(t, catalog, dataDir)
	manager.Open = func(string, string) error { return nil }
	key := sessions.Key("codex", testID)
	launch, err := manager.Launch(key, "codex", testID, cwd, codexHome)
	if err != nil {
		t.Fatal(err)
	}
	// The worker was recorded as running but no process holds the lock.
	writeTerminalState(t, dataDir, launch.ID, key, terminal.StatusRunning)

	status := serve(t, s, "GET", "/api/status", "127.0.0.1:7433", "", "", "", "")
	var body struct {
		Launches []terminal.Launch `json:"launches"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Launches) != 1 || body.Launches[0].Status != terminal.StatusUnknown {
		t.Fatalf("status before acknowledge = %+v", body.Launches)
	}

	// confirmed:false and a missing confirmation are request errors.
	for _, payload := range []string{`{"confirmed":false}`, `{}`} {
		response := serve(t, s, "POST", "/api/launches/"+launch.ID+"/acknowledge",
			"127.0.0.1:7433", "", "same-origin", "application/json", payload)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("acknowledge %s = %d %s", payload, response.Code, response.Body.String())
		}
		if !strings.Contains(errorMessage(t, response.Body.Bytes()), "确认") {
			t.Fatalf("acknowledge %s error is not readable", payload)
		}
	}
	// Unknown IDs are 404, not a silent success.
	missing := serve(t, s, "POST", "/api/launches/"+strings.Repeat("9", 32)+"/acknowledge",
		"127.0.0.1:7433", "", "same-origin", "application/json", `{"confirmed":true}`)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("acknowledge unknown launch = %d %s", missing.Code, missing.Body.String())
	}
	// The write endpoint keeps the JSON-only guard.
	notJSON := serve(t, s, "POST", "/api/launches/"+launch.ID+"/acknowledge",
		"127.0.0.1:7433", "", "same-origin", "text/plain", `{"confirmed":true}`)
	if notJSON.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("acknowledge non-JSON = %d", notJSON.Code)
	}

	response := serve(t, s, "POST", "/api/launches/"+launch.ID+"/acknowledge",
		"127.0.0.1:7433", "", "same-origin", "application/json", `{"confirmed":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("acknowledge: %d %s", response.Code, response.Body.String())
	}
	var acknowledged map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &acknowledged); err != nil {
		t.Fatal(err)
	}
	if acknowledged["status"] != "acknowledged" {
		t.Fatalf("acknowledge body = %v", acknowledged)
	}

	status = serve(t, s, "GET", "/api/status", "127.0.0.1:7433", "", "", "", "")
	if err := json.Unmarshal(status.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Launches) != 1 || body.Launches[0].Status != terminal.StatusExited {
		t.Fatalf("status after acknowledge = %+v", body.Launches)
	}

	reopened := serve(t, s, "POST", "/api/sessions/"+key+"/open",
		"127.0.0.1:7433", "", "same-origin", "application/json", "{}")
	if reopened.Code != http.StatusOK {
		t.Fatalf("reopen after acknowledge = %d %s", reopened.Code, reopened.Body.String())
	}
	var second terminal.Launch
	if err := json.Unmarshal(reopened.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.ID == launch.ID {
		t.Fatal("reopen reused the acknowledged launch ID")
	}
}

// TestAcknowledgeRefusesLiveWorker confirms the API never clears (and never
// kills) a launch whose worker still owns the session lock.
func TestAcknowledgeRefusesLiveWorker(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	writeCodexTranscript(t, codexHome, cwd)
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	dataDir := t.TempDir()
	s, manager := testTerminalServer(t, catalog, dataDir)
	manager.Open = func(string, string) error { return nil }
	key := sessions.Key("codex", testID)
	launch, err := manager.Launch(key, "codex", testID, cwd, codexHome)
	if err != nil {
		t.Fatal(err)
	}
	writeTerminalState(t, dataDir, launch.ID, key, terminal.StatusRunning)
	lockKey := launchLockKey(t, dataDir, launch.ID)

	lock := flock.New(filepath.Join(dataDir, "launches", lockKey+".lock"))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		t.Fatalf("hold live session lock: %v %v", locked, err)
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()

	response := serve(t, s, "POST", "/api/launches/"+launch.ID+"/acknowledge",
		"127.0.0.1:7433", "", "same-origin", "application/json", `{"confirmed":true}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("acknowledge live worker = %d %s", response.Code, response.Body.String())
	}
	if message := errorMessage(t, response.Body.Bytes()); !strings.Contains(message, "仍在运行") {
		t.Fatalf("live acknowledge error = %q", message)
	}
	if !heldLockStillAlive(t, dataDir, lockKey) {
		t.Fatal("acknowledge released the live worker's lock")
	}
	state := serve(t, s, "GET", "/api/status", "127.0.0.1:7433", "", "", "", "")
	var body struct {
		Launches []terminal.Launch `json:"launches"`
	}
	if err := json.Unmarshal(state.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Launches) != 1 || body.Launches[0].Status != terminal.StatusRunning {
		t.Fatalf("live launch changed after refused acknowledge: %+v", body.Launches)
	}
}

// TestAcknowledgeRefusesRecordedExitWhileWorkerRuns is the A3 API regression:
// the state file said exited, but the worker still held the session lock. The
// derived status alone used to be enough to clear the record and release its
// reservation, which could hand one native session to a second Agent.
func TestAcknowledgeRefusesRecordedExitWhileWorkerRuns(t *testing.T) {
	codexHome := t.TempDir()
	cwd := t.TempDir()
	writeCodexTranscript(t, codexHome, cwd)
	catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: codexHome}})
	catalog.Refresh()
	dataDir := t.TempDir()
	s, manager := testTerminalServer(t, catalog, dataDir)
	manager.Open = func(string, string) error { return nil }
	key := sessions.Key("codex", testID)
	launch, err := manager.Launch(key, "codex", testID, cwd, codexHome)
	if err != nil {
		t.Fatal(err)
	}
	// A worker can write a terminal state and still hold its session lock while
	// it finishes console teardown.
	writeTerminalState(t, dataDir, launch.ID, key, terminal.StatusExited)
	lockKey := launchLockKey(t, dataDir, launch.ID)

	lock := flock.New(filepath.Join(dataDir, "launches", lockKey+".lock"))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		t.Fatalf("hold live session lock: %v %v", locked, err)
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()

	response := serve(t, s, "POST", "/api/launches/"+launch.ID+"/acknowledge",
		"127.0.0.1:7433", "", "same-origin", "application/json", `{"confirmed":true}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("acknowledge exited record with a live worker = %d %s",
			response.Code, response.Body.String())
	}
	if message := errorMessage(t, response.Body.Bytes()); !strings.Contains(message, "仍在运行") {
		t.Fatalf("live acknowledge error = %q", message)
	}
	if !heldLockStillAlive(t, dataDir, lockKey) {
		t.Fatal("acknowledge released the live worker's lock")
	}
	state, err := os.ReadFile(launchStatePath(dataDir, launch.ID))
	if err != nil {
		t.Fatal(err)
	}
	var recorded terminal.State
	if err := json.Unmarshal(state, &recorded); err != nil {
		t.Fatal(err)
	}
	if recorded.Status != terminal.StatusExited {
		t.Fatalf("refused acknowledge changed the record: %+v", recorded)
	}
	// The reserved key stays claimed, so a second open cannot start a worker.
	if _, err := manager.Launch(key, "codex", testID, cwd, codexHome); err == nil {
		t.Fatal("the blocked session was reopened after a refused acknowledge")
	}
}

// heldLockStillAlive verifies the test-held lock: a fresh probe must fail while
// the original lock object still owns it.
func launchLockKey(t *testing.T, dataDir, id string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dataDir, "launches", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec terminal.Spec
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	return spec.SessionLockKey()
}

func heldLockStillAlive(t *testing.T, dataDir, key string) bool {
	t.Helper()
	probe := flock.New(filepath.Join(dataDir, "launches", key+".lock"))
	ok, err := probe.TryLock()
	if err != nil {
		t.Fatalf("probe lock: %v", err)
	}
	if ok {
		_ = probe.Unlock()
		_ = probe.Close()
		return false
	}
	return true
}
