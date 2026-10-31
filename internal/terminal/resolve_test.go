package terminal

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestResolveFindsNpmEntryPoints covers the Windows reality: `codex` and
// `claude` on PATH are .cmd shims that os/exec must never run under a PTY.
// Resolution has to find the real entry point next to the shim.
func TestResolveFindsNpmEntryPoints(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows npm shim layout")
	}
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "codex.cmd"),
		"& \"$basedir/node$exe\" \"$basedir/node_modules/@openai/codex/bin/codex.js\" $args\r\n")
	writeTestFile(t, filepath.Join(bin, "node.exe"), "")
	codexEntry := filepath.Join(bin, "node_modules", "@openai", "codex", "bin", "codex.js")
	writeTestFile(t, codexEntry, "")
	t.Setenv("PATH", bin)

	got, err := Resolve("codex", "")
	if err != nil {
		t.Fatalf("resolve codex: %v", err)
	}
	if !samePath(got, codexEntry) {
		t.Fatalf("codex entry = %q, want %q", got, codexEntry)
	}

	claudeBin := t.TempDir()
	writeTestFile(t, filepath.Join(claudeBin, "claude.cmd"),
		"& \"$basedir/node_modules/@anthropic-ai/claude-code/bin/claude.exe\"   $args\r\n")
	claudeEntry := filepath.Join(claudeBin, "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	writeTestFile(t, claudeEntry, "")
	t.Setenv("PATH", claudeBin)

	got, err = Resolve("claude", "")
	if err != nil {
		t.Fatalf("resolve claude: %v", err)
	}
	if !samePath(got, claudeEntry) {
		t.Fatalf("claude entry = %q, want %q", got, claudeEntry)
	}
}

func TestResolveMissingAgentExplainsInstallAndOverride(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := Resolve("codex", "")
	if err == nil {
		t.Fatal("missing codex resolved")
	}
	for _, want := range []string{"未找到 codex", "PATH", "--codex-bin"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

func TestResolveWrapperWithoutEntryPointAsksForOverride(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows npm shim layout")
	}
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "codex.cmd"), "echo not a real wrapper\r\n")
	t.Setenv("PATH", bin)
	_, err := Resolve("codex", "")
	if err == nil {
		t.Fatal("unresolvable wrapper accepted")
	}
	if !strings.Contains(err.Error(), "--codex-bin") {
		t.Fatalf("error %q must point at the override flag", err)
	}
}

func TestResolveOverride(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "codex-real.exe")
	writeTestFile(t, real, "")

	got, err := Resolve("codex", real)
	if err != nil {
		t.Fatalf("override: %v", err)
	}
	if !samePath(got, real) {
		t.Fatalf("override resolved to %q, want %q", got, real)
	}

	if _, err = Resolve("codex", filepath.Join(dir, "missing.exe")); err == nil {
		t.Fatal("missing override accepted")
	} else if !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("missing override error = %q", err)
	}

	if runtime.GOOS == "windows" {
		writeTestFile(t, filepath.Join(dir, "node.exe"), "")
		wrapper := filepath.Join(dir, "codex.cmd")
		writeTestFile(t, wrapper, "& \"$basedir/node_modules/@openai/codex/bin/codex.js\" %*\r\n")
		writeTestFile(t, filepath.Join(dir, "node_modules", "@openai", "codex", "bin", "codex.js"), "")
		got, err = Resolve("codex", wrapper)
		if err != nil {
			t.Fatalf("wrapper override: %v", err)
		}
		if !strings.Contains(got, "codex.js") {
			t.Fatalf("wrapper override resolved to %q", got)
		}
	}
}

func TestResolveRejectsUnsupportedAgent(t *testing.T) {
	if _, err := Resolve("cursor", ""); err == nil {
		t.Fatal("unsupported agent resolved")
	}
}

func TestNodeRuntimeMissingIsReadable(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("script entry point layout")
	}
	dir := t.TempDir()
	entry := filepath.Join(dir, "node_modules", "@openai", "codex", "bin", "codex.js")
	writeTestFile(t, entry, "")
	t.Setenv("PATH", t.TempDir())
	// Resolve must not silently return a .js entry the worker cannot execute.
	_, err := Resolve("codex", entry)
	if err == nil {
		t.Fatal(".js entry without node accepted")
	}
	if !strings.Contains(err.Error(), "Node.js") {
		t.Fatalf("error = %q", err)
	}
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}
