package agentcatalog

import (
	"errors"
	"testing"

	"agentrepo/internal/agentstate"
)

type fakeDefaultAgent struct {
	Agent
	name  string
	state agentstate.Adapter
}

func (f fakeDefaultAgent) Name() string              { return f.name }
func (f fakeDefaultAgent) State() agentstate.Adapter { return f.state }

type fakeResolveState struct {
	agentstate.Adapter
	home string
	err  error
}

func (f fakeResolveState) ResolveHome(string) (string, error) { return f.home, f.err }

func TestDefaultConfigForAgentsUsesResolveHomeAndSkipsErrors(t *testing.T) {
	cfg := defaultConfigForAgents([]Agent{
		fakeDefaultAgent{name: "extra", state: fakeResolveState{home: "/tmp/extra-home"}},
		fakeDefaultAgent{name: "broken", state: fakeResolveState{err: errors.New("no home")}},
		fakeDefaultAgent{name: "empty", state: fakeResolveState{home: ""}},
		fakeDefaultAgent{name: "nilstate", state: nil},
	})
	if got := cfg.Get("extra").Home; got != "/tmp/extra-home" {
		t.Fatalf("extra home = %q, want /tmp/extra-home", got)
	}
	if _, ok := cfg.Agents["broken"]; ok {
		t.Fatalf("broken agent should be skipped: %+v", cfg.Agents)
	}
	if _, ok := cfg.Agents["empty"]; ok {
		t.Fatalf("empty home agent should be skipped: %+v", cfg.Agents)
	}
	if _, ok := cfg.Agents["nilstate"]; ok {
		t.Fatalf("nil state agent should be skipped: %+v", cfg.Agents)
	}
}
