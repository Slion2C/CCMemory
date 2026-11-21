package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	terminal "agentrepo/internal/terminal"
)

// TestBridgeLockInputAbandonsCanceledWaiter is the unit contract behind P1-3:
// waiting for the shared input lock must end with the request context, and the
// abandoned acquisition must be released rather than leaked.
func TestBridgeLockInputAbandonsCanceledWaiter(t *testing.T) {
	bridge := &Bridge{}
	bridge.inputMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if bridge.lockInput(ctx) {
		t.Fatal("lockInput acquired a held lock after its context ended")
	}
	bridge.inputMu.Unlock()
	// The late acquisition goroutine releases the lock once it arrives; until
	// then the bridge must not stay locked forever.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bridge.inputMu.TryLock() {
			bridge.inputMu.Unlock()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("canceled lockInput leaked the input lock")
}

// TestWorkerInputDropsTimedOutGhostKeystrokes proves the process-level P1-3
// behavior: while /checkpoint-gate holds the input lock, a request whose client
// already gave up must not later write its prompt into the PTY.
func TestWorkerInputDropsTimedOutGhostKeystrokes(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	specPath := writeLaunchSpec(t, t.TempDir(), terminal.Spec{
		Key: strings.Repeat("e1", 16), Agent: "codex", SessionID: testSessionID,
		CWD: t.TempDir(), Home: t.TempDir(), Executable: selfExecutable(t),
		Args: []string{"-test.run=^TestFakeAgentProcess$"},
	})
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	_, out, _ := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")
	endpoint := readEndpointFile(t, specPath)

	// The legitimate checkpoint gate holds the shared input lock for up to 12
	// seconds while its own caller is still connected.
	gateRequest, err := http.NewRequest(http.MethodPost, "http://"+endpoint.Address+"/checkpoint-gate", nil)
	if err != nil {
		t.Fatal(err)
	}
	gateRequest.Header.Set("Authorization", "Bearer "+endpoint.Token)
	gate, err := http.DefaultClient.Do(gateRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Body.Close()
	if gate.StatusCode != http.StatusOK {
		t.Fatalf("checkpoint gate status = %d", gate.StatusCode)
	}

	// The GUI request times out while the gate still holds the lock.
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	raw := `{"id":"ghost-one","text":"ghost-input\r","managed":false}`
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+endpoint.Address+"/input", strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+endpoint.Token)
	start := time.Now()
	response, err := http.DefaultClient.Do(request)
	elapsed := time.Since(start)
	// Either the server's 408 or the client's deadline error is acceptable; the
	// point is that the call ends with the timeout instead of waiting out the
	// gate.
	if err == nil {
		_ = response.Body.Close()
		if response.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("timed-out /input status = %d", response.StatusCode)
		}
	}
	if elapsed > 5*time.Second {
		t.Fatalf("timed-out /input waited %v for the gate", elapsed)
	}

	// Closing the gate context releases the lock. A leaked acquisition would now
	// deliver the abandoned prompt; the cancellation-aware path must not.
	_ = gate.Body.Close()
	time.Sleep(400 * time.Millisecond)
	if strings.Contains(out.String(), "ghost-input") || strings.Contains(out.String(), "ECHO:ghost-input") {
		t.Fatalf("abandoned prompt reached the PTY: %q", out.String())
	}
}

// TestWorkerInputStillWorksAfterCanceledRequest proves the cancellation path
// leaves the input lock usable for the next legitimate request.
func TestWorkerInputStillWorksAfterCanceledRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	specPath := writeLaunchSpec(t, t.TempDir(), terminal.Spec{
		Key: strings.Repeat("e2", 16), Agent: "codex", SessionID: testSessionID,
		CWD: t.TempDir(), Home: t.TempDir(), Executable: selfExecutable(t),
		Args: []string{"-test.run=^TestFakeAgentProcess$"},
	})
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	_, out, _ := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")
	endpoint := readEndpointFile(t, specPath)

	post := func(ctx context.Context, id, text string) (*http.Response, error) {
		raw, err := json.Marshal(map[string]any{"id": id, "text": text, "managed": true})
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+endpoint.Address+"/input", strings.NewReader(string(raw)))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Authorization", "Bearer "+endpoint.Token)
		return http.DefaultClient.Do(request)
	}

	// Hold the lock through the checkpoint gate, then cancel one request while
	// it waits for it. This is the exact ghost-input window.
	gateRequest, err := http.NewRequest(http.MethodPost, "http://"+endpoint.Address+"/checkpoint-gate", nil)
	if err != nil {
		t.Fatal(err)
	}
	gateRequest.Header.Set("Authorization", "Bearer "+endpoint.Token)
	gate, err := http.DefaultClient.Do(gateRequest)
	if err != nil {
		t.Fatal(err)
	}
	if gate.StatusCode != http.StatusOK {
		t.Fatalf("checkpoint gate status = %d", gate.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	response, err := post(ctx, "canceled-one", "canceled-input\r")
	cancel()
	if err == nil {
		_ = response.Body.Close()
	}
	_ = gate.Body.Close()
	time.Sleep(200 * time.Millisecond)

	// The next call must be accepted and delivered exactly once.
	response, err = post(context.Background(), "after-cancel", "after-cancel\r")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("post-cancel /input status = %d", response.StatusCode)
	}
	waitForOutput(t, out, "ECHO:after-cancel")
	time.Sleep(250 * time.Millisecond)
	if strings.Contains(out.String(), "canceled-input") {
		t.Fatalf("canceled prompt reached the PTY: %q", out.String())
	}
}
