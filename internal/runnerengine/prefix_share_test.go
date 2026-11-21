package runnerengine

import (
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
	"agentrepo/internal/sessions"
)

// P1-14: the protocol observation pool and the live worker share one
// prefix-digest cache instance, so one append cannot force both sides to rehash
// the acknowledged prefix separately.
func TestProtocolRunnerAndLiveSyncSharePrefixDigestCache(t *testing.T) {
	cfg := Config{
		DataDir: t.TempDir(), State: agentstate.New(claude.State{}, codex.State{}),
		DeltaInterval: time.Hour, CanonicalInterval: time.Hour, DeltaBytesPerHour: 1 << 30,
	}
	adapters := map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}}
	protocol := NewProtocolRunner(cfg, fixedSource{}, nil, nil, adapters)
	if protocol.PrefixDigests == nil {
		t.Fatal("NewProtocolRunner must create a prefix-digest cache when none is injected")
	}
	live := NewLiveSync(cfg, protocol, fixedSource{}, lookupHub{}, adapters)
	t.Cleanup(func() { closeTestPreparations(t, live) })
	if live.prefixDigests != protocol.PrefixDigests {
		t.Fatal("LiveSync did not reuse the protocol runner's prefix-digest cache")
	}

	// An injected cache is honoured too, so a composition root can share one
	// instance across both constructors.
	injected := livesync.NewPrefixDigestCache()
	cfg.PrefixDigests = injected
	protocol = NewProtocolRunner(cfg, fixedSource{}, nil, nil, adapters)
	if protocol.PrefixDigests != injected {
		t.Fatal("NewProtocolRunner ignored an injected prefix-digest cache")
	}
	live = NewLiveSync(cfg, protocol, fixedSource{}, lookupHub{}, adapters)
	t.Cleanup(func() { closeTestPreparations(t, live) })
	if live.prefixDigests != injected {
		t.Fatal("LiveSync ignored the injected protocol-runner cache")
	}
}
