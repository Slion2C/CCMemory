package runner

import (
	"testing"
	"time"
)

// A Hub start that cannot acquire the native session used to retry on every
// step, spawning a new Agent each time. The backoff must grow, cap, and reset.
func TestStartRetryBacksOffAndResets(t *testing.T) {
	p := &ProtocolRunner{}
	if _, delayed := p.startRetryWait("run-1"); delayed {
		t.Fatal("a run without failures must not wait")
	}
	if got := p.noteStartFailure("run-1"); got != startRetryBase {
		t.Fatalf("first delay = %s, want %s", got, startRetryBase)
	}
	if got := p.noteStartFailure("run-1"); got != 2*startRetryBase {
		t.Fatalf("second delay = %s, want %s", got, 2*startRetryBase)
	}
	if wait, delayed := p.startRetryWait("run-1"); !delayed || wait <= 0 || wait > 4*startRetryBase {
		t.Fatalf("wait = %s delayed=%v", wait, delayed)
	}

	for i := 0; i < 12; i++ {
		p.noteStartFailure("run-1")
	}
	if got := p.noteStartFailure("run-1"); got != startRetryMaxWait {
		t.Fatalf("delay must cap at %s, got %s", startRetryMaxWait, got)
	}

	// Another run keeps its own window.
	if _, delayed := p.startRetryWait("run-2"); delayed {
		t.Fatal("backoff leaked across runs")
	}

	p.clearStartFailure("run-1")
	if _, delayed := p.startRetryWait("run-1"); delayed {
		t.Fatal("a successful acquisition must clear the window")
	}
	if time.Until(p.startRetry["run-2"].next) > 0 {
		t.Fatal("clearing one run touched another")
	}
}

// A window that already elapsed must not keep the run waiting.
func TestStartRetryExpires(t *testing.T) {
	p := &ProtocolRunner{}
	p.noteStartFailure("run")
	st := p.startRetry["run"]
	st.next = time.Now().Add(-time.Second)
	p.startRetry["run"] = st
	if _, delayed := p.startRetryWait("run"); delayed {
		t.Fatal("an elapsed window must allow the next attempt")
	}
}
