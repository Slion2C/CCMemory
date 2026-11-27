package runnerengine

import (
	"testing"
	"time"
)

// P1-11: NewProtocolRunner derives NativeReadAsync from the option the engine
// received. The production wiring lives in engine.go's Options literal; this
// table proves the flag follows DeltaInterval, and zero keeps the synchronous
// Step path.
func TestNewProtocolRunnerDerivesNativeReadAsyncFromDeltaInterval(t *testing.T) {
	cases := []struct {
		name    string
		delta   time.Duration
		wantRun bool
	}{
		{"disabled", 0, false},
		{"enabled", 60 * time.Second, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Options{DataDir: t.TempDir(), DeltaInterval: tc.delta}
			p := NewProtocolRunner(cfg, fixedSource{}, nil, nil, nil)
			if p.NativeReadAsync != tc.wantRun {
				t.Fatalf("DeltaInterval=%v produced NativeReadAsync=%v, want %v", tc.delta, p.NativeReadAsync, tc.wantRun)
			}
		})
	}
}

// P1-11: the effective async path is runner.ProtocolRunner.observe ->
// observeMode(..., NativeReadAsync) -> advanceAsync/asyncResult. That path is
// covered in internal/runner (TestAsyncObservationAppliesFinishedReadOnALaterStep)
// with the flag set directly; this test pins the production wiring so the flag
// cannot silently fall back to the synchronous Step path. engine.go is the only
// place that passes DeltaInterval into this constructor, so the mapping here is
// the seam the engine integration relies on.
func TestNewProtocolRunnerNativeReadAsyncIsTheProductionFlag(t *testing.T) {
	cfg := Options{DataDir: t.TempDir(), DeltaInterval: time.Minute}
	p := NewProtocolRunner(cfg, fixedSource{}, nil, nil, nil)
	if !p.NativeReadAsync {
		t.Fatal("a DeltaInterval-enabled runner must hand native reads to the async observation pool")
	}
}
