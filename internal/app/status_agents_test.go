package app

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/transport/httpapi"
)

func TestServeStatusIncludesCatalogAgentsInLocalAndHubModes(t *testing.T) {
	catalog := agentcatalog.DefaultAgents()
	// OpenCode has no handoff roles until phase 6, so the UI must not offer it
	// as a handoff target.
	handoff := map[string]bool{"claude": true, "codex": true, "opencode": false}
	want := make([]httpapi.AgentInfo, 0, len(catalog))
	for _, agent := range catalog {
		want = append(want, httpapi.AgentInfo{Name: agent.Name(), Display: agent.Display(), Handoff: handoff[agent.Name()]})
	}

	assertAgents := func(t *testing.T, body []byte) {
		t.Helper()
		var payload struct {
			Agents []httpapi.AgentInfo `json:"agents"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("decode /api/status: %v (%s)", err, body)
		}
		if len(payload.Agents) != len(want) {
			t.Fatalf("got agents %+v, want %+v", payload.Agents, want)
		}
		for i := range want {
			if payload.Agents[i] != want[i] {
				t.Fatalf("agent[%d] = %+v, want %+v", i, payload.Agents[i], want[i])
			}
		}
	}

	t.Run("local", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		proc := start(t, ctx, Config{
			Kind:    Local,
			Port:    0,
			DataDir: t.TempDir(),
			Assets:  testAssets(),
			AgentConfig: AgentConfig{
				CodexHome:  t.TempDir(),
				ClaudeHome: t.TempDir(),
			},
		})
		defer func() {
			cancel()
			proc.wait(t)
		}()

		code, statusRaw, _ := hubDo(t, proc.info.Addr, http.MethodGet, "/api/status", "", "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/status: %d %s", code, statusRaw)
		}
		assertAgents(t, statusRaw)
	})

	t.Run("hub", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		proc := start(t, ctx, Config{
			Kind:    Hub,
			Port:    0,
			DataDir: t.TempDir(),
			Assets:  testAssets(),
			HubConfig: HubConfig{
				AdminPassword: hubPassword,
			},
		})
		defer func() {
			cancel()
			proc.wait(t)
		}()

		cookie := loginAdmin(t, proc.info.Addr)
		code, statusRaw, _ := hubDo(t, proc.info.Addr, http.MethodGet, "/api/status", cookie, "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/status: %d %s", code, statusRaw)
		}
		assertAgents(t, statusRaw)
	})
}
