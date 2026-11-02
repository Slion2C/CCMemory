package gitmeta

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestResolvedPathReleasesOriginalReservation(t *testing.T) {
	original := evalSymlinks
	t.Cleanup(func() { evalSymlinks = original })
	directory := filepath.Join(t.TempDir(), "link")
	target := filepath.Join(t.TempDir(), "target")
	evalSymlinks = func(string) (string, error) { return target, nil }
	for i := 0; i < 32; i++ {
		if got := resolveLocalPath(context.Background(), directory); got != target {
			t.Fatalf("resolved path = %q, want %q", got, target)
		}
		deadline := time.Now().Add(time.Second)
		for {
			localResolve.Lock()
			_, reserved := localResolve.inFlight[directory]
			localResolve.Unlock()
			if !reserved {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("resolution left the original path reserved")
			}
			time.Sleep(time.Millisecond)
		}
	}
}
