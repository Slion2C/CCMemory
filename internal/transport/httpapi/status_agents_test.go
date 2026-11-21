package httpapi

import (
	"encoding/json"
	"testing"

	sessions "agentrepo/internal/sessions"
	testsupport "agentrepo/internal/testsupport"
)

func TestStatusReturnsConfiguredAgentsInOrder(t *testing.T) {
	catalog := testsupport.NewCatalog([]sessions.Root{
		{Agent: "codex", Home: t.TempDir()},
	})
	s, _ := testTerminalServer(t, catalog, t.TempDir())
	s.Agents = []AgentInfo{
		{Name: "codex", Display: "Codex"},
		{Name: "custom", Display: "Custom"},
	}

	w := serve(t, s, "GET", "/api/status", "127.0.0.1:7433", "", "", "", "")
	if w.Code != 200 {
		t.Fatalf("GET /api/status: %d %s", w.Code, w.Body.String())
	}

	var payload struct {
		Agents []AgentInfo `json:"agents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if len(payload.Agents) != 2 || payload.Agents[0] != (AgentInfo{Name: "codex", Display: "Codex"}) || payload.Agents[1] != (AgentInfo{Name: "custom", Display: "Custom"}) {
		t.Fatalf("unexpected agents: %+v", payload.Agents)
	}
}
