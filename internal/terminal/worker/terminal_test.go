package worker

import (
	claude "agentrepo/internal/agents/claude"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	terminal "agentrepo/internal/terminal"
	records "agentrepo/internal/terminal/internal/records"
)

const testSessionID = "11111111-1111-4111-8111-111111111111"

func selfExecutable(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return self
}

// TestBuildResumeArguments pins the only Agent-specific resume contract this
// ticket adds: the shared Adapter.ResumeArgs result, never a bypass flag.
func TestBuildResumeArguments(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	exe := selfExecutable(t)

	codex, err := buildForTest("codex", testSessionID, cwd, home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if len(codex.Args) != 2 || codex.Args[0] != "resume" || codex.Args[1] != testSessionID {
		t.Fatalf("codex args = %v", codex.Args)
	}

	claude, err := buildForTest("claude", testSessionID, cwd, home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if len(claude.Args) != 2 || claude.Args[0] != "--resume" || claude.Args[1] != testSessionID {
		t.Fatalf("claude args = %v", claude.Args)
	}

	// A new session (empty native ID, ticket #11's path) has no resume args.
	fresh, err := buildForTest("codex", "", cwd, home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Args) != 0 {
		t.Fatalf("new session args = %v", fresh.Args)
	}

	for _, spec := range []terminal.Spec{codex, claude} {
		for _, arg := range spec.Args {
			for _, banned := range []string{"dangerously", "bypass", "approval", "--full-auto", "--yolo", "--sandbox"} {
				if strings.Contains(strings.ToLower(arg), banned) {
					t.Fatalf("argument %q bypasses native auth/approval/sandbox", arg)
				}
			}
		}
	}
}

func TestBuildValidatesIdentityAndWorkingDirectory(t *testing.T) {
	cwd := t.TempDir()
	exe := selfExecutable(t)
	cases := []struct {
		name    string
		agent   string
		id      string
		cwd     string
		wantErr string
	}{
		{name: "unsupported agent", agent: "cursor", id: testSessionID, cwd: cwd, wantErr: "不支持"},
		{name: "non uuid", agent: "codex", id: "not-a-uuid", cwd: cwd, wantErr: "原生会话 ID 格式无效"},
		{name: "flag injection", agent: "codex", id: "--last", cwd: cwd, wantErr: "原生会话 ID 格式无效"},
		{name: "traversal", agent: "codex", id: "../../auth.json", cwd: cwd, wantErr: "原生会话 ID 格式无效"},
		{name: "missing cwd", agent: "codex", id: testSessionID, cwd: filepath.Join(cwd, "missing"), wantErr: "工作目录"},
		{name: "relative cwd", agent: "codex", id: testSessionID, cwd: "relative", wantErr: "绝对路径"},
		{name: "empty cwd", agent: "codex", id: testSessionID, cwd: "", wantErr: "工作目录"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := buildForTest(c.agent, c.id, c.cwd, "", exe)
			if err == nil {
				t.Fatalf("buildForTest(%q, %q, %q) accepted", c.agent, c.id, c.cwd)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error %q does not mention %q", err, c.wantErr)
			}
			if _, ok := terminal.UserMessage(err); !ok {
				t.Fatalf("error %q is not a user-facing launch error", err)
			}
		})
	}
}

func TestCommandPointsAtNativeCWDAndHome(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	exe := selfExecutable(t)

	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "stale"))
	spec, err := buildForTest("codex", testSessionID, cwd, home, exe)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := Command(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !SamePath(cmd.Dir, cwd) {
		t.Fatalf("cmd.Dir = %q, want %q", cmd.Dir, cwd)
	}
	want := "CODEX_HOME=" + home
	if !hasEnv(cmd.Env, want) {
		t.Fatalf("env lacks %q: %v", want, cmd.Env)
	}
	if hasEnvPrefixFold(cmd.Env, "CODEX_HOME=") && countEnvPrefixFold(cmd.Env, "CODEX_HOME=") != 1 {
		t.Fatalf("CODEX_HOME must be replaced, not duplicated: %v", cmd.Env)
	}

	claudeHome := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "stale"))
	claude, err := buildForTest("claude", testSessionID, cwd, claudeHome, exe)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err = Command(claude)
	if err != nil {
		t.Fatal(err)
	}
	if !hasEnv(cmd.Env, "CLAUDE_CONFIG_DIR="+claudeHome) || countEnvPrefixFold(cmd.Env, "CLAUDE_CONFIG_DIR=") != 1 {
		t.Fatalf("CLAUDE_CONFIG_DIR not replaced exactly once: %v", cmd.Env)
	}
}

func TestCommandRejectsLaunchWithoutMatchingDescriptor(t *testing.T) {
	exe := selfExecutable(t)
	for name, spec := range map[string]terminal.Spec{
		"missing":  {Agent: "codex", CWD: t.TempDir(), Executable: exe},
		"mismatch": {Agent: "codex", CLI: claude.CLI, CWD: t.TempDir(), Executable: exe},
	} {
		if _, err := Command(spec); err == nil {
			t.Fatalf("%s descriptor accepted", name)
		}
	}
}

func TestCommandRejectsShellWrappers(t *testing.T) {
	cwd := t.TempDir()
	for _, name := range []string{"codex.cmd", "codex.ps1", "codex.bat"} {
		exe := filepath.Join(t.TempDir(), name)
		WriteTestFile(t, exe, "")
		spec := withCLI(terminal.Spec{Agent: "codex", CWD: cwd, Executable: exe})
		if _, err := Command(spec); err == nil {
			t.Fatalf("%s accepted for PTY execution", name)
		}
	}
}

func TestLaunchWritesSpecAndReportsOpening(t *testing.T) {
	dir := t.TempDir()
	m, err := newManagerForTest(dir)
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	home := t.TempDir()
	m.Executables["codex"] = selfExecutable(t)
	var openedSelf, openedSpec string
	m.Open = func(self, spec string) error {
		openedSelf, openedSpec = self, spec
		return nil
	}

	key := strings.Repeat("ab", 16)
	launch, err := m.Launch(key, "codex", testSessionID, cwd, home)
	if err != nil {
		t.Fatal(err)
	}
	if launch.Status != terminal.StatusOpening || launch.Key != key || launch.Agent != "codex" || launch.CWD != cwd {
		t.Fatalf("launch = %+v", launch)
	}
	if len(launch.ID) != 32 || strings.ToLower(launch.ID) != launch.ID {
		t.Fatalf("launch id = %q", launch.ID)
	}
	if launch.Created.IsZero() || time.Since(launch.Created) > time.Minute {
		t.Fatalf("created = %v", launch.Created)
	}
	if !SamePath(openedSelf, m.Self) || openedSpec != filepath.Join(dir, "launches", launch.ID+".json") {
		t.Fatalf("opened self=%q spec=%q", openedSelf, openedSpec)
	}

	data, err := os.ReadFile(openedSpec)
	if err != nil {
		t.Fatal(err)
	}
	var spec terminal.Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.ID != launch.ID || spec.Key != key || spec.Agent != "codex" || spec.SessionID != testSessionID {
		t.Fatalf("spec identity = %+v", spec)
	}
	if spec.CWD != cwd || spec.Home != home || !SamePath(spec.Executable, selfExecutable(t)) {
		t.Fatalf("spec paths = %+v", spec)
	}
	if len(spec.Args) != 2 || spec.Args[0] != "resume" {
		t.Fatalf("spec args = %v", spec.Args)
	}

	states := m.States()
	if len(states) != 1 || states[0].ID != launch.ID || states[0].Status != terminal.StatusOpening {
		t.Fatalf("states = %+v", states)
	}
}

func TestLaunchFailuresAreUserFacingAndCleanUp(t *testing.T) {
	dir := t.TempDir()
	m, err := newManagerForTest(dir)
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	home := t.TempDir()

	m.Executables["codex"] = filepath.Join(t.TempDir(), "missing-codex.exe")
	_, err = m.Launch(strings.Repeat("cd", 16), "codex", testSessionID, cwd, home)
	if err == nil {
		t.Fatal("missing executable launched")
	}
	if _, ok := terminal.UserMessage(err); !ok {
		t.Fatalf("missing executable error %q is not user-facing", err)
	}

	m.Executables["codex"] = selfExecutable(t)
	removed := filepath.Join(t.TempDir(), "gone")
	_, err = m.Launch(strings.Repeat("cd", 16), "codex", testSessionID, removed, home)
	if err == nil {
		t.Fatal("missing cwd launched")
	}
	if msg, ok := terminal.UserMessage(err); !ok || !strings.Contains(msg, "工作目录") {
		t.Fatalf("missing cwd error = %q, %v", err, ok)
	}

	// A window that cannot be opened must not leave a launch behind.
	m.Open = func(string, string) error { return os.ErrPermission }
	if _, err := m.Launch(strings.Repeat("cd", 16), "codex", testSessionID, cwd, home); err == nil {
		t.Fatal("open failure ignored")
	}
	if states := m.States(); len(states) != 0 {
		t.Fatalf("failed open left launch records: %+v", states)
	}
}

func TestStatesReadsWorkerWrittenState(t *testing.T) {
	dir := t.TempDir()
	m, err := newManagerForTest(dir)
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	m.Executables["claude"] = selfExecutable(t)
	m.Open = func(string, string) error { return nil }
	launch, err := m.Launch(strings.Repeat("ef", 16), "claude", testSessionID, cwd, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	state := terminal.State{
		ID: launch.ID, Key: launch.Key, Agent: "claude", CWD: cwd,
		Status: terminal.StatusFailed, Error: "原生窗口启动失败", Created: launch.Created,
	}
	stateData, _ := json.Marshal(state)
	statePath := records.StatePathFor(filepath.Join(dir, "launches", launch.ID+".json"))
	if err := os.WriteFile(statePath, stateData, 0o600); err != nil {
		t.Fatal(err)
	}

	states := m.States()
	if len(states) != 1 {
		t.Fatalf("states = %+v", states)
	}
	if states[0].Status != terminal.StatusFailed || states[0].Error != "原生窗口启动失败" {
		t.Fatalf("state = %+v", states[0])
	}
}

func hasEnv(env []string, want string) bool {
	for _, value := range env {
		if strings.EqualFold(value, want) {
			return true
		}
	}
	return false
}

func countEnvPrefixFold(env []string, prefix string) int {
	count := 0
	for _, value := range env {
		if strings.HasPrefix(strings.ToUpper(value), strings.ToUpper(prefix)) {
			count++
		}
	}
	return count
}

func hasEnvPrefixFold(env []string, prefix string) bool {
	return countEnvPrefixFold(env, prefix) > 0
}
