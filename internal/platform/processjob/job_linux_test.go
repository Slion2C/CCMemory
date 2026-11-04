//go:build linux

package processjob

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This helper deliberately leaves a setsid child outside the worker's process
// group. Killing a process group must not satisfy the tree-zero contract.
func TestNamespaceHelper(t *testing.T) {
	if os.Getenv("AGENTREPO_NAMESPACE_HELPER") == "" {
		return
	}
	if os.Getenv("AGENTREPO_NAMESPACE_CHILD") == "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNamespaceHelper$")
		cmd.Env = append(os.Environ(), "AGENTREPO_NAMESPACE_CHILD=2")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			panic(err)
		}
		os.Exit(0) // orphan a second-generation child outside both process groups
	}
	if os.Getenv("AGENTREPO_NAMESPACE_CHILD") == "2" {
		raw, _ := os.ReadFile("/proc/self/status")
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "NSpid:") {
				_ = os.WriteFile(os.Getenv("AGENTREPO_NAMESPACE_FILE"), []byte(strings.Fields(line)[1]), 0600)
			}
		}
		for {
			time.Sleep(time.Second)
		}
	}
	if os.Getpid() != 1 {
		panic("worker is not PID namespace init")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestNamespaceHelper$")
	cmd.Env = append(os.Environ(), "AGENTREPO_NAMESPACE_CHILD=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		panic(err)
	}
	for {
		if _, err := os.Stat(os.Getenv("AGENTREPO_NAMESPACE_FILE")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if os.Getenv("AGENTREPO_NAMESPACE_EXIT") == "1" {
		os.Exit(0)
	}
	for {
		time.Sleep(time.Second)
	}
}

func TestNamespaceStopsDetachedDescendants(t *testing.T) {
	if os.Getenv("AGENTREPO_TEST_PID_NAMESPACE") != "1" {
		t.Skip("requires user/PID namespace permissions; run container E2E")
	}
	for _, natural := range []bool{false, true} {
		t.Run(fmt.Sprint("natural=", natural), func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "child")
			env := append(os.Environ(), "AGENTREPO_NAMESPACE_HELPER=1", "AGENTREPO_NAMESPACE_FILE="+file)
			if natural {
				env = append(env, "AGENTREPO_NAMESPACE_EXIT=1")
			}
			j, err := Start(os.Args[0], []string{"-test.run=^TestNamespaceHelper$"}, env)
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			deadline := time.Now().Add(5 * time.Second)
			var pid int
			for time.Now().Before(deadline) {
				raw, _ := os.ReadFile(file)
				pid, _ = strconv.Atoi(string(raw))
				if pid > 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if pid == 0 {
				t.Fatal("namespace helper never started")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if !natural {
				if n, err := j.Active(); err != nil || n == 0 {
					t.Fatalf("live boundary: %d %v", n, err)
				}
				if err := j.Stop(ctx); err != nil {
					t.Fatal(err)
				}
			}
			for {
				n, err := j.Active()
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					break
				}
				if ctx.Err() != nil {
					t.Fatal(ctx.Err())
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
				t.Fatalf("detached descendant %d survived namespace teardown: %v", pid, err)
			}
		})
	}
}
