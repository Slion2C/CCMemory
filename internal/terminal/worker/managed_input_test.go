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
	post := func(id, text string) int {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"id": id, "text": text, "managed": true})
		req, _ := http.NewRequest("POST", "http://"+ep.Address+"/input", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	sendMode(t, conn, true)
	readModeControl(t, conn)
	if status := post("one", "managed-once\r"); status != 409 {
		t.Fatalf("writer allowed GUI: %d", status)
	}
	if strings.Contains(out.String(), "ECHO:managed-once") {
		t.Fatal("blocked GUI entered PTY")
	}
	sendMode(t, conn, false)
	readModeControl(t, conn)
	if status := post("one", "managed-once\r"); status != 204 {
		t.Fatalf("read-only GUI rejected: %d", status)
	}
	waitForOutput(t, out, "ECHO:managed-once")
	if status := post("one", "managed-once\r"); status != 204 {
		t.Fatalf("retry rejected: %d", status)
	}
	// FIFO barrier: after this second command is echoed, any duplicate of the
	// first command would already have reached the fake Agent.
	if status := post("two", "managed-barrier\r"); status != 204 {
		t.Fatal(status)
	}
	waitForOutput(t, out, "ECHO:managed-barrier")
	if strings.Count(out.String(), "ECHO:managed-once") != 1 {
		t.Fatalf("duplicate PTY delivery: %s", out.String())
	}
}
