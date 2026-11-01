package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const canarySecret = "CANARY-SECRET-9f3a2c"

func TestProbeReportsVersionWithoutCredentialFiles(t *testing.T) {
	dir := t.TempDir()
	exe := buildFake(t, dir, "codex.exe", fakeVersionSource)
	for _, name := range []string{"auth.json", "credentials.json", ".git-credentials"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(canarySecret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snap := Probe(exe, filepath.Join(dir, "missing-claude.exe"))
	body, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, canarySecret) || strings.Contains(text, "CANARY-SECRET") {
		t.Fatalf("probe included credential material: %s", text)
	}
	if snap.OS != runtime.GOOS || snap.Arch != runtime.GOARCH || snap.Hostname == "" {
		t.Fatalf("environment = %+v", snap)
	}
	if len(snap.Capabilities.Agents) != 2 {
		t.Fatalf("agents = %+v", snap.Capabilities.Agents)
	}
	codex := snap.Capabilities.Agents[0]
	if codex.Name != "codex" || !codex.Available || !strings.Contains(codex.Version, "9.9.9") || codex.Path != exe {
		t.Fatalf("codex = %+v", codex)
	}
	claude := snap.Capabilities.Agents[1]
	if claude.Name != "claude" || claude.Available || claude.Version != "" {
		t.Fatalf("claude = %+v", claude)
	}
}

func TestVersionProbeTimesOut(t *testing.T) {
	dir := t.TempDir()
	exe := buildFake(t, dir, "slow.exe", fakeSleepSource)
	done := make(chan string, 1)
	go func() { done <- commandVersion(exe) }()
	select {
	case got := <-done:
		if strings.Contains(got, canarySecret) {
			t.Fatalf("slow probe returned %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("version probe exceeded 3s deadline")
	}
}

func buildFake(t *testing.T, dir, name, source string) string {
	t.Helper()
	srcDir := filepath.Join(dir, name+"-src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module fakeagent\n\ngo 1.25.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name)
	cmd := exec.Command(goBin, "build", "-o", out, ".")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if body, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake agent: %v\n%s", err, body)
	}
	return out
}

const fakeVersionSource = `package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("codex 9.9.9")
		return
	}
	fmt.Println("CANARY-SECRET-wrong-invocation")
	os.Exit(1)
}
`

const fakeSleepSource = `package main

import "time"

func main() {
	time.Sleep(30 * time.Second)
}
`
