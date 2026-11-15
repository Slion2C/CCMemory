package command

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Test descriptors mirror the Agent packages' exported CLI values; this
// package cannot import them without a cycle.
var (
	codexCLI  = CLI{Name: "codex", HomeVars: []HomeVar{{Name: "CODEX_HOME"}}, Entries: []string{"node_modules/@openai/codex/bin/codex.js"}, DaemonOptOut: "--no-daemon"}
	claudeCLI = CLI{Name: "claude", HomeVars: []HomeVar{{Name: "CLAUDE_CONFIG_DIR"}}, Entries: []string{"node_modules/@anthropic-ai/claude-code/bin/claude.exe"}, Hooks: HookSettingsJSON}
)

func WriteTestFile(t *testing.T, path, content string) {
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
	WriteTestFile(t, filepath.Join(bin, "codex.cmd"),
		"& \"$basedir/node$exe\" \"$basedir/node_modules/@openai/codex/bin/codex.js\" $args\r\n")
	WriteTestFile(t, filepath.Join(bin, "node.exe"), "")
	codexEntry := filepath.Join(bin, "node_modules", "@openai", "codex", "bin", "codex.js")
	WriteTestFile(t, codexEntry, "")
	t.Setenv("PATH", bin)

	got, err := Resolve(codexCLI, "")
	if err != nil {
		t.Fatalf("resolve codex: %v", err)
	}
	if !SamePath(got, codexEntry) {
		t.Fatalf("codex entry = %q, want %q", got, codexEntry)
	}

	claudeBin := t.TempDir()
	WriteTestFile(t, filepath.Join(claudeBin, "claude.cmd"),
		"& \"$basedir/node_modules/@anthropic-ai/claude-code/bin/claude.exe\"   $args\r\n")
	claudeEntry := filepath.Join(claudeBin, "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	WriteTestFile(t, claudeEntry, "")
	t.Setenv("PATH", claudeBin)

	got, err = Resolve(claudeCLI, "")
	if err != nil {
		t.Fatalf("resolve claude: %v", err)
	}
	if !SamePath(got, claudeEntry) {
		t.Fatalf("claude entry = %q, want %q", got, claudeEntry)
	}
}

func TestResolveMissingAgentExplainsInstallAndOverride(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := Resolve(codexCLI, "")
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
	WriteTestFile(t, filepath.Join(bin, "codex.cmd"), "echo not a real wrapper\r\n")
	t.Setenv("PATH", bin)
	_, err := Resolve(codexCLI, "")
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
	WriteTestFile(t, real, "")

	got, err := Resolve(codexCLI, real)
	if err != nil {
		t.Fatalf("override: %v", err)
	}
	if !SamePath(got, real) {
		t.Fatalf("override resolved to %q, want %q", got, real)
	}

	if _, err = Resolve(codexCLI, filepath.Join(dir, "missing.exe")); err == nil {
		t.Fatal("missing override accepted")
	} else if !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("missing override error = %q", err)
	}

	if runtime.GOOS == "windows" {
		WriteTestFile(t, filepath.Join(dir, "node.exe"), "")
		wrapper := filepath.Join(dir, "codex.cmd")
		WriteTestFile(t, wrapper, "& \"$basedir/node_modules/@openai/codex/bin/codex.js\" %*\r\n")
		WriteTestFile(t, filepath.Join(dir, "node_modules", "@openai", "codex", "bin", "codex.js"), "")
		got, err = Resolve(codexCLI, wrapper)
		if err != nil {
			t.Fatalf("wrapper override: %v", err)
		}
		if !strings.Contains(got, "codex.js") {
			t.Fatalf("wrapper override resolved to %q", got)
		}
	}
}

func TestResolveRejectsUnnamedAgent(t *testing.T) {
	if _, err := Resolve(CLI{}, ""); err == nil {
		t.Fatal("unnamed agent resolved")
	}
}

func TestEnvironmentReplacesHomeVariable(t *testing.T) {
	base := []string{"PATH=/bin", "codex_home=/stale"}
	got := Environment(codexCLI, "/new", base)
	want := []string{"PATH=/bin", "CODEX_HOME=/new"}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := Environment(CLI{Name: "plain"}, "/new", base); len(got) != len(base) {
		t.Fatalf("CLI without HomeVars changed env: %v", got)
	}
	parent := CLI{Name: "gemini", HomeVars: []HomeVar{{Name: "GEMINI_CLI_HOME", Rel: ".."}}}
	got = Environment(parent, filepath.Join("u", ".gemini"), nil)
	if len(got) != 1 || got[0] != "GEMINI_CLI_HOME=u" {
		t.Fatalf("parent home = %v", got)
	}

	t.Run("multi-var and unset", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "isolated")
		nativeHome := filepath.Join(root, "data", "opencode")
		cli := CLI{
			Name: "opencode",
			HomeVars: []HomeVar{
				{Name: "XDG_DATA_HOME", Rel: ".."},
				{Name: "XDG_CONFIG_HOME", Rel: "../../config"},
				{Name: "XDG_STATE_HOME", Rel: "../../state"},
			},
			Unset: []string{"OPENCODE_DB", "OTHER_UNSET"},
		}
		in := []string{
			"KEEP=yes",
			"xdg_data_home=/stale/data",
			"opencode_db=/real/opencode.db",
			"OTHER_UNSET=1",
		}
		got := Environment(cli, nativeHome, in)
		want := []string{
			"KEEP=yes",
			"XDG_DATA_HOME=" + filepath.Join(root, "data"),
			"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
			"XDG_STATE_HOME=" + filepath.Join(root, "state"),
		}
		if strings.Join(got, ";") != strings.Join(want, ";") {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("skip default", func(t *testing.T) {
		userHome := t.TempDir()
		t.Setenv("HOME", userHome)
		t.Setenv("USERPROFILE", userHome)
		cli := CLI{
			Name:     "opencode",
			HomeVars: []HomeVar{{Name: "XDG_DATA_HOME", Rel: ".."}},
			Unset:    []string{"OPENCODE_DB"},
			SkipDefault: &DefaultHome{
				Env:      "XDG_DATA_HOME",
				Fallback: ".local/share",
				Sub:      "opencode",
			},
		}
		fallbackDefault := filepath.Join(userHome, ".local", "share", "opencode")
		baseFallback := []string{"KEEP=1", "OPENCODE_DB=/custom/db"}
		if got := Environment(cli, fallbackDefault, baseFallback); strings.Join(got, ";") != strings.Join(baseFallback, ";") {
			t.Fatalf("fallback default should be untouched: got %v, want %v", got, baseFallback)
		}
		if runtime.GOOS == "windows" {
			upper := strings.ToUpper(fallbackDefault)
			if got := Environment(cli, upper, baseFallback); strings.Join(got, ";") != strings.Join(baseFallback, ";") {
				t.Fatalf("case-insensitive Windows default should be untouched: got %v", got)
			}
		}

		xdgBaseDir := filepath.Join(t.TempDir(), "xdg")
		envDefault := filepath.Join(xdgBaseDir, "opencode")
		baseWithEnv := []string{"xdg_data_home=" + xdgBaseDir, "OPENCODE_DB=/custom/db"}
		if runtime.GOOS != "windows" {
			baseWithEnv[0] = "XDG_DATA_HOME=" + xdgBaseDir
		}
		if got := Environment(cli, envDefault, baseWithEnv); strings.Join(got, ";") != strings.Join(baseWithEnv, ";") {
			t.Fatalf("env default should be untouched: got %v, want %v", got, baseWithEnv)
		}

		otherHome := filepath.Join(t.TempDir(), "isolated", "data", "opencode")
		got := Environment(cli, otherHome, baseWithEnv)
		want := []string{"XDG_DATA_HOME=" + filepath.Dir(otherHome)}
		if strings.Join(got, ";") != strings.Join(want, ";") {
			t.Fatalf("non-default home should inject HomeVars and drop Unset: got %v, want %v", got, want)
		}
	})

	t.Run("legacy JSON unmarshal", func(t *testing.T) {
		var legacyCodex CLI
		if err := json.Unmarshal([]byte(`{"name":"codex","homeEnv":"CODEX_HOME","daemonOptOut":"--no-daemon"}`), &legacyCodex); err != nil {
			t.Fatal(err)
		}
		if len(legacyCodex.HomeVars) != 1 || legacyCodex.HomeVars[0] != (HomeVar{Name: "CODEX_HOME"}) {
			t.Fatalf("legacy codex HomeVars = %+v", legacyCodex.HomeVars)
		}
		got := Environment(legacyCodex, "/legacy", []string{"CODEX_HOME=/old"})
		if len(got) != 1 || got[0] != "CODEX_HOME=/legacy" {
			t.Fatalf("legacy codex env = %v", got)
		}

		var legacyParent CLI
		if err := json.Unmarshal([]byte(`{"name":"gemini","homeEnv":"GEMINI_CLI_HOME","homeParent":true}`), &legacyParent); err != nil {
			t.Fatal(err)
		}
		if len(legacyParent.HomeVars) != 1 || legacyParent.HomeVars[0] != (HomeVar{Name: "GEMINI_CLI_HOME", Rel: ".."}) {
			t.Fatalf("legacy parent HomeVars = %+v", legacyParent.HomeVars)
		}
		got = Environment(legacyParent, filepath.Join("u", ".gemini"), nil)
		if len(got) != 1 || got[0] != "GEMINI_CLI_HOME=u" {
			t.Fatalf("legacy parent env = %v", got)
		}
	})
}

func TestNodeRuntimeMissingIsReadable(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("script entry point layout")
	}
	dir := t.TempDir()
	entry := filepath.Join(dir, "node_modules", "@openai", "codex", "bin", "codex.js")
	WriteTestFile(t, entry, "")
	t.Setenv("PATH", t.TempDir())
	// Resolve must not silently return a .js entry the worker cannot execute.
	_, err := Resolve(codexCLI, entry)
	if err == nil {
		t.Fatal(".js entry without node accepted")
	}
	if !strings.Contains(err.Error(), "Node.js") {
		t.Fatalf("error = %q", err)
	}
}

func SamePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}
