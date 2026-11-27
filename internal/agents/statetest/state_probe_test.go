package statetest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"

	agentstate "agentrepo/internal/agentstate"
)

const fakeClaudeSource = `package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	joined := strings.Join(os.Args[1:], " ")
	if marker := os.Getenv("FAKE_ENV_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte(os.Getenv("CLAUDE_CONFIG_DIR")), 0o600)
	}
	if joined == "--version" {
		if os.Getenv("FAKE_SLEEP") != "" {
			time.Sleep(30 * time.Second)
		}
		version := os.Getenv("FAKE_VERSION")
		if version == "" {
			version = "2.1.316 (Claude Code)"
		}
		fmt.Println(version)
		if os.Getenv("FAKE_HUGE") != "" {
			fmt.Print(strings.Repeat("x", 4096))
		}
		return
	}
	if joined == "auth status" {
		if marker := os.Getenv("FAKE_AUTH_MARKER"); marker != "" {
			_ = os.WriteFile(marker, []byte("called"), 0o600)
		}
		if os.Getenv("FAKE_AUTH_SLEEP") != "" {
			time.Sleep(30 * time.Second)
		}
		switch os.Getenv("FAKE_AUTH") {
		case "out":
			fmt.Println(` + "`" + `{"loggedIn":false,"authMethod":"none"}` + "`" + `)
		case "bad":
			fmt.Println("not json")
		case "nofield":
			fmt.Println(` + "`" + `{"authMethod":"oauth_token"}` + "`" + `)
		case "exit":
			fmt.Fprintln(os.Stderr, "denied")
			os.Exit(2)
		default:
			fmt.Println(` + "`" + `{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}` + "`" + `)
		}
		return
	}
	fmt.Println("unexpected invocation")
	os.Exit(1)
}
`

// fakeCLIRoot is created once per test process by TestMain and removed after the
// run. Building a fake CLI costs a full `go build`; doing it for every probe
// test creates many short-lived .exe files that Windows Defender scans on write,
// which delays the following `--version` invocations.
var fakeCLIRoot string

// fakeCLIs caches the built executable of every distinct source by its sha256.
// A failed build is never stored, so a later test retries instead of reusing a
// bad result.
var fakeCLIs sync.Map

// fakeCLIBuildMu serializes builds so two callers cannot compile the same
// source twice; the cache is still safe to read concurrently without it.
var fakeCLIBuildMu sync.Mutex

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agentrepo-statetest-cli-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create fake CLI directory: %v\n", err)
		os.Exit(1)
	}
	fakeCLIRoot = dir
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintf(os.Stderr, "remove fake CLI directory: %v\n", err)
	}
	os.Exit(code)
}

func buildFakeClaude(t *testing.T) string {
	return buildProbeCLI(t, fakeClaudeSource)
}

// buildProbeCLI returns a process-wide cached executable for source. Tests that
// need different behavior vary it through environment variables at run time,
// not by rebuilding, so one build per source is enough.
func buildProbeCLI(t *testing.T, source string) string {
	t.Helper()
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
	if cached, ok := fakeCLIs.Load(key); ok {
		return cached.(string)
	}
	fakeCLIBuildMu.Lock()
	defer fakeCLIBuildMu.Unlock()
	if cached, ok := fakeCLIs.Load(key); ok {
		return cached.(string)
	}
	bin, err := compileProbeCLI(key, source)
	if err != nil {
		t.Fatalf("build fake claude: %v", err)
	}
	fakeCLIs.Store(key, bin)
	return bin
}

func compileProbeCLI(key, source string) (string, error) {
	srcDir, err := os.MkdirTemp(fakeCLIRoot, "src-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(srcDir) }()
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module fakeclaude\n\ngo 1.25.0\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(source), 0o600); err != nil {
		return "", err
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", err
	}
	out := filepath.Join(fakeCLIRoot, "claude-fake-"+key)
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	cmd := exec.Command(goBin, "build", "-o", out, ".")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if body, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, body)
	}
	// Execute the fresh image once with a generous deadline so a first-run scan
	// cannot consume the readiness probe's own timeout. The result is ignored.
	warmCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	warm := exec.CommandContext(warmCtx, out, "--version")
	_ = warm.Run()
	return out, nil
}

func TestProbeTargetReadsVersionAndAuthStatus(t *testing.T) {
	bin := buildFakeClaude(t)
	home := t.TempDir()
	target, err := testStateEngine().ProbeTargetFor(context.Background(), claude.Agent, bin, home)
	if err != nil {
		t.Fatal(err)
	}
	if target.AgentVersion != "2.1.316" || !target.AuthReady || target.AuthMethod != "oauth_token" {
		t.Fatalf("target = %+v", target)
	}
	if target.Home != home || target.OS == "" {
		t.Fatalf("target = %+v", target)
	}
}

func TestProbeTargetReportsNotReadyWithoutFailing(t *testing.T) {
	cases := []string{"out", "bad", "nofield", "exit"}
	for _, mode := range cases {
		t.Run(mode, func(t *testing.T) {
			bin := buildFakeClaude(t)
			t.Setenv("FAKE_AUTH", mode)
			target, err := testStateEngine().ProbeTargetFor(context.Background(), claude.Agent, bin, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if target.AuthReady || target.AuthDetail == "" {
				t.Fatalf("target = %+v", target)
			}
		})
	}
}

func TestProbeTargetSkipsAuthForOutOfRangeVersion(t *testing.T) {
	bin := buildFakeClaude(t)
	t.Setenv("FAKE_VERSION", "2.2.0")
	marker := filepath.Join(t.TempDir(), "auth-called")
	t.Setenv("FAKE_AUTH_MARKER", marker)
	target, err := testStateEngine().ProbeTargetFor(context.Background(), claude.Agent, bin, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if target.AgentVersion != "2.2.0" || target.AuthReady {
		t.Fatalf("target = %+v", target)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("auth status must not run for an unsupported CLI version")
	}
}

func TestProbeTargetPassesClaudeConfigDir(t *testing.T) {
	bin := buildFakeClaude(t)
	home := t.TempDir()
	marker := filepath.Join(t.TempDir(), "env")
	t.Setenv("FAKE_ENV_MARKER", marker)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "stale"))
	if _, err := testStateEngine().ProbeTargetFor(context.Background(), claude.Agent, bin, home); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != home {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, want %q", data, home)
	}
}

func TestProbeTargetUsesEnvHomeWhenEmpty(t *testing.T) {
	bin := buildFakeClaude(t)
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	target, err := testStateEngine().ProbeTargetFor(context.Background(), claude.Agent, bin, "")
	if err != nil {
		t.Fatal(err)
	}
	if target.Home != home {
		t.Fatalf("home = %q", target.Home)
	}
}

func TestProbeTargetTimeoutAndBadVersion(t *testing.T) {
	bin := buildFakeClaude(t)
	t.Setenv("FAKE_SLEEP", "1")
	// The caller's deadline must bound the probe, independent of the 5s
	// production default: the fake CLI sleeps for 30s, so returning before the
	// global bound proves the shorter context won.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := testStateEngine().ProbeTargetFor(ctx, claude.Agent, bin, t.TempDir()); !errors.Is(err, agentstate.ErrProbeFailed) {
		t.Fatalf("error = %v", err)
	}
	if elapsed := time.Since(start); elapsed < time.Second || elapsed > 3*time.Second {
		t.Fatalf("probe did not stop at the caller deadline: took %s", elapsed)
	}

	t.Setenv("FAKE_SLEEP", "")
	t.Setenv("FAKE_VERSION", "no version here")
	if _, err := testStateEngine().ProbeTargetFor(context.Background(), claude.Agent, bin, t.TempDir()); !errors.Is(err, agentstate.ErrProbeFailed) {
		t.Fatalf("error = %v", err)
	}
}

func TestProbeTargetCapsNoisyOutput(t *testing.T) {
	bin := buildFakeClaude(t)
	t.Setenv("FAKE_HUGE", "1")
	target, err := testStateEngine().ProbeTargetFor(context.Background(), claude.Agent, bin, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if target.AgentVersion != "2.1.316" {
		t.Fatalf("version = %q", target.AgentVersion)
	}
}

func TestProbeTargetReportsMissingCLI(t *testing.T) {
	_, err := testStateEngine().ProbeTargetFor(context.Background(), claude.Agent, filepath.Join(t.TempDir(), "missing-claude"), t.TempDir())
	if !errors.Is(err, agentstate.ErrCLIUnavailable) {
		t.Fatalf("error = %v", err)
	}
}

func TestSanitizeProbeTextStripsControls(t *testing.T) {
	got := agentstate.SanitizeProbeText("\x00abc\r\n" + strings.Repeat("d", 200))
	if strings.Contains(got, "\x00") || len([]rune(got)) > 120 {
		t.Fatalf("sanitized = %q", got)
	}
}
