package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	command "agentrepo/internal/agents/command"
)

const canarySecret = "CANARY-SECRET-9f3a2c"

// fakeBinRoot is created once per test process by TestMain. Cached fake
// executables keep a stable path across repeated -count runs, so Windows
// Defender scans each new image once instead of once per probe test. Rebuilding
// every fake into a fresh t.TempDir() made the first `--version` execution of
// each new .exe contend with that scan and exceed the probe deadline.
var fakeBinRoot string

// fakeBins caches built executables by name+source. A failed build is never
// stored, so a later test retries instead of reusing a bad result.
var fakeBins sync.Map

// fakeBinBuildMu serializes builds so concurrent callers cannot compile the
// same source twice; cache reads stay safe without it.
var fakeBinBuildMu sync.Mutex

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agentrepo-runner-fake-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create fake binary directory: %v\n", err)
		os.Exit(1)
	}
	fakeBinRoot = dir
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintf(os.Stderr, "remove fake binary directory: %v\n", err)
	}
	os.Exit(code)
}

// shortenVersionTimeout temporarily shrinks the version probe deadline so a
// timeout test finishes quickly instead of waiting for the 5s production bound.
func shortenVersionTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	original := versionTimeout
	versionTimeout = d
	t.Cleanup(func() { versionTimeout = original })
}

func TestProbeReportsVersionWithoutCredentialFiles(t *testing.T) {
	exe := buildFake(t, "codex.exe", fakeVersionSource)
	dir := filepath.Dir(exe)
	for _, name := range []string{"auth.json", "credentials.json", ".git-credentials"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(canarySecret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snap := Probe([]AgentBin{{CLI: command.CLI{Name: "codex"}, Bin: exe}, {CLI: command.CLI{Name: "claude"}, Bin: filepath.Join(dir, "missing-claude.exe")}})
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
	node := buildFake(t, "node.exe", fakeNodeSource)
	if filepath.Base(node) != "node.exe" {
		t.Fatalf("node = %s", node)
	}
	// nodeRuntime resolves the runtime beside the .js entry, so the script lives
	// in the cached node's directory.
	script := filepath.Join(filepath.Dir(node), "codex.js")
	if err := os.WriteFile(script, []byte("process.stdout.write('not-executed')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := probeAgent(command.CLI{Name: "codex"}, script)
	if !got.Available || !strings.Contains(got.Version, "4.5.6") || got.Path != script {
		t.Fatalf("js probe = %+v", got)
	}
	if strings.Contains(got.Version, "not-executed") || utf8.RuneCountInString(got.Version) > 120 {
		t.Fatalf("version limit failed: %q", got.Version)
	}

	slowNode := buildFake(t, "node.exe", fakeSleepSource)
	slowScript := filepath.Join(filepath.Dir(slowNode), "codex.js")
	if err := os.WriteFile(slowScript, []byte("nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	shortenVersionTimeout(t, 300*time.Millisecond)
	done := make(chan string, 1)
	go func() { done <- commandVersion(slowScript) }()
	select {
	case version := <-done:
		if strings.Contains(version, canarySecret) {
			t.Fatalf("slow js probe returned %q", version)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("javascript version probe exceeded the shortened deadline")
	}
}

func TestVersionProbeTimesOut(t *testing.T) {
	exe := buildFake(t, "slow.exe", fakeSleepSource)
	shortenVersionTimeout(t, 300*time.Millisecond)
	done := make(chan string, 1)
	go func() { done <- commandVersion(exe) }()
	select {
	case got := <-done:
		if strings.Contains(got, canarySecret) {
			t.Fatalf("slow probe returned %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("version probe exceeded the shortened deadline")
	}
}

// buildFake returns a process-wide cached fake executable. The file keeps the
// requested base name because nodeRuntime looks for "node.exe" beside a .js
// entry; each distinct source therefore gets its own cache directory.
func buildFake(t *testing.T, name, source string) string {
	t.Helper()
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(name+"\x00"+source)))
	if cached, ok := fakeBins.Load(key); ok {
		return cached.(string)
	}
	fakeBinBuildMu.Lock()
	defer fakeBinBuildMu.Unlock()
	if cached, ok := fakeBins.Load(key); ok {
		return cached.(string)
	}
	out, err := compileFake(key, name, source)
	if err != nil {
		t.Fatalf("build fake agent: %v", err)
	}
	fakeBins.Store(key, out)
	return out
}

func compileFake(key, name, source string) (string, error) {
	dir := filepath.Join(fakeBinRoot, key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module fakeagent\n\ngo 1.25.0\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(source), 0o600); err != nil {
		return "", err
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", err
	}
	out := filepath.Join(dir, name)
	cmd := exec.Command(goBin, "build", "-o", out, ".")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if body, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, body)
	}
	// Execute the new image once with a generous deadline so the operating
	// system's first-run scan completes here rather than inside a probe whose
	// deadline is only versionTimeout. The fake sleepers exit immediately when
	// FAKE_WARM is set.
	warmCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	warm := exec.CommandContext(warmCtx, out)
	warm.Env = append(os.Environ(), "FAKE_WARM=1")
	_ = warm.Run()
	return out, nil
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

import (
	"os"
	"time"
)

func main() {
	if os.Getenv("FAKE_WARM") != "" {
		return
	}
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
