//go:build windows

package processjob_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/platform/processjob"
)

func TestStopVerifiesDescendantsEvenAfterRootExits(t *testing.T) {
	if os.Getenv("JOB_HELPER") == "child" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	if os.Getenv("JOB_HELPER") == "parent" {
		child := exec.Command(os.Args[0], "-test.run=TestStopVerifiesDescendantsEvenAfterRootExits")
		child.Env = append(os.Environ(), "JOB_HELPER=child")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		_ = os.WriteFile(os.Getenv("JOB_READY"), []byte("ready"), 0600)
		os.Exit(0)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	job, err := processjob.Start(os.Args[0], []string{"-test.run=TestStopVerifiesDescendantsEvenAfterRootExits"}, append(os.Environ(), "JOB_HELPER=parent", "JOB_READY="+ready))
	if err != nil {
		t.Fatal(err)
	}
	defer job.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := job.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if count, err := job.Active(); err != nil || count != 0 {
		t.Fatalf("surviving descendants: %d %v", count, err)
	}
	if err := job.Stop(ctx); err != nil {
		t.Fatalf("duplicate stop: %v", err)
	}
}
