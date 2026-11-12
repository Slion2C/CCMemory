package worker

import (
	"agentrepo/internal/terminal"
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestWorkerManagedInputHonorsWriterLeaseAndDeduplicates(t *testing.T) {
	specPath := writeLaunchSpec(t, t.TempDir(), terminal.Spec{
		Key: strings.Repeat("b2", 16), Agent: "codex", SessionID: testSessionID,
		CWD: t.TempDir(), Home: t.TempDir(), Executable: selfExecutable(t), Args: []string{"-test.run=^TestFakeAgentProcess$"},
	})
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	_, out, _ := startWorkerForTest(t, specPath)
	waitForStatus(t, specPath, terminal.StatusRunning)
	waitForOutput(t, out, "FAKE-READY")
	conn, ep := dialWorker(t, specPath)
	defer conn.CloseNow()
	drainHandshake(t, conn, false)
	post := func(id, text, holder string) int {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"id": id, "text": text, "managed": true, "inputHolder": holder})
		req, _ := http.NewRequest("POST", "http://"+ep.Address+"/input", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	// Read-only terminal must also block GUI chat input.
	if status := post("one", "managed-once\r", ""); status != 409 {
		t.Fatalf("read-only allowed GUI: %d", status)
	}
	if strings.Contains(out.String(), "ECHO:managed-once") {
		t.Fatal("blocked read-only GUI entered PTY")
	}

	sendMode(t, conn, true)
	mode := readModeControl(t, conn)
	if mode.Holder == "" {
		t.Fatal("writer mode frame did not include holder token")
	}
	// Another window without the matching holder token is rejected.
	if status := post("one", "managed-once\r", "other-window"); status != 409 {
		t.Fatalf("non-holder allowed GUI: %d", status)
	}
	if strings.Contains(out.String(), "ECHO:managed-once") {
		t.Fatal("non-holder GUI entered PTY")
	}

	// The browser holding the terminal writer lease may write via GUI chat too.
	if status := post("one", "managed-once\r", mode.Holder); status != 204 {
		t.Fatalf("holder GUI rejected: %d", status)
	}
	waitForOutput(t, out, "ECHO:managed-once")
	if status := post("one", "managed-once\r", mode.Holder); status != 204 {
		t.Fatalf("retry rejected: %d", status)
	}
	// FIFO barrier: after this second command is echoed, any duplicate of the
	// first command would already have reached the fake Agent.
	if status := post("two", "managed-barrier\r", mode.Holder); status != 204 {
		t.Fatal(status)
	}
	waitForOutput(t, out, "ECHO:managed-barrier")
	if strings.Count(out.String(), "ECHO:managed-once") != 1 {
		t.Fatalf("duplicate PTY delivery: %s", out.String())
	}

	// Releasing the terminal input lock immediately blocks new GUI chat writes,
	// while an already delivered receipt still deduplicates cleanly.
	sendMode(t, conn, false)
	released := readModeControl(t, conn)
	if released.Holder != "" {
		t.Fatalf("read-only mode frame leaked holder: %q", released.Holder)
	}
	if status := post("one", "managed-once\r", ""); status != 204 {
		t.Fatalf("delivered receipt retry after release = %d", status)
	}
	if status := post("three", "after-release\r", mode.Holder); status != 409 {
		t.Fatalf("released lock allowed new GUI write: %d", status)
	}
}
