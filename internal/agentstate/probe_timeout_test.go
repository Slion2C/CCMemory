package agentstate

import (
	"testing"
	"time"
)

type timedProbeAdapter struct {
	*fakeBaseAdapter
}

func (timedProbeAdapter) VersionProbeTimeout() time.Duration { return 10 * time.Second }
func (timedProbeAdapter) AuthProbeTimeout() time.Duration    { return 15 * time.Second }

type partialTimedAdapter struct {
	*fakeBaseAdapter
}

func (partialTimedAdapter) AuthProbeTimeout() time.Duration { return 20 * time.Second }

// probeTimeouts falls back to the default bound for an adapter that declares
// none, and accepts a per-probe override including a partial declaration.
func TestProbeTimeouts(t *testing.T) {
	version, auth := probeTimeouts(newFakeBaseAdapter("plain"))
	if version != probeTimeout || auth != probeTimeout {
		t.Fatalf("defaults = %v/%v, want %v", version, auth, probeTimeout)
	}
	version, auth = probeTimeouts(timedProbeAdapter{newFakeBaseAdapter("timed")})
	if version != 10*time.Second || auth != 15*time.Second {
		t.Fatalf("custom = %v/%v", version, auth)
	}
	version, auth = probeTimeouts(partialTimedAdapter{newFakeBaseAdapter("partial")})
	if version != probeTimeout || auth != 20*time.Second {
		t.Fatalf("partial = %v/%v", version, auth)
	}
}
