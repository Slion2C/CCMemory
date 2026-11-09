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
	"unicode/utf8"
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

func TestJavaScriptEntryUsesNodeAndKeepsProbeLimits(t *testing.T) {
	dir := t.TempDir()
	node := buildFake(t, dir, "node.exe", fakeNodeSource)
	if filepath.Base(node) != "node.exe" {
		t.Fatalf("node = %s", node)
	}
	script := filepath.Join(dir, "codex.js")
	if err := os.WriteFile(script, []byte("process.stdout.write('not-executed')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := probeAgent("codex", script)
	if !got.Available || !strings.Contains(got.Version, "4.5.6") || got.Path != script {
		t.Fatalf("js probe = %+v", got)
	}
	if strings.Contains(got.Version, "not-executed") || utf8.RuneCountInString(got.Version) > 120 {
		t.Fatalf("version limit failed: %q", got.Version)
	}

	slowDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(slowDir, "codex.js"), []byte("nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = buildFake(t, slowDir, "node.exe", fakeSleepSource)
	done := make(chan string, 1)
	go func() { done <- commandVersion(filepath.Join(slowDir, "codex.js")) }()
	select {
	case version := <-done:
		if strings.Contains(version, canarySecret) {
			t.Fatalf("slow js probe returned %q", version)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("javascript version probe exceeded the 3s deadline")
	}
}

func TestVersionProbeSkipsWrapperDiagnostics(t *testing.T) {
	// Shape of the real npm Codex entry on a machine where codex cannot create
	// its arg0 PATH aliases: the warning comes first, the version second.
	got := sanitizeVersion("WARNING: failed to clean up stale arg0 temp dirs: 拒绝访问。 (os error 5)\ncodex-cli 0.167.0\n")
	if got != "codex-cli 0.167.0" {
		t.Fatalf("version = %q, want the version line", got)
	}
	if got := sanitizeVersion("codex-cli 0.167.0\n"); got != "codex-cli 0.167.0" {
		t.Fatalf("plain version = %q", got)
	}
	if got := sanitizeVersion("error: something broke"); got != "" {
		t.Fatalf("diagnostic-only output = %q, want empty", got)
	}
	if got := sanitizeVersion("2.1.143 (Claude Code)"); got != "2.1.143 (Claude Code)" {
		t.Fatalf("claude version = %q", got)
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

const fakeNodeSource = `package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	joined := strings.Join(os.Args[1:], " ")
	if strings.Contains(joined, ".js") && strings.Contains(joined, "--version") {
		fmt.Println("codex 4.5.6 " + strings.Repeat("v", 400))
		return
	}
	fmt.Println("direct-js")
	os.Exit(1)
}
`
