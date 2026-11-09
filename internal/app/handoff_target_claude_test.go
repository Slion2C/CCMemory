package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/redact"
)

const fakeClaudeTargetSource = `package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

func main() {
	if counter := os.Getenv("FAKE_CLAUDE_COUNTER"); counter != "" {
		f, _ := os.OpenFile(counter, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if f != nil {
			_, _ = f.WriteString("run\n")
			_ = f.Close()
		}
	}
	cwd, _ := os.Getwd()
	rawMessage, _ := io.ReadAll(os.Stdin)
	message := string(rawMessage)
	if report := os.Getenv("FAKE_CLAUDE_REPORT"); report != "" {
		raw, _ := json.MarshalIndent(map[string]any{
			"args": os.Args[1:], "cwd": cwd,
			"configDir": os.Getenv("CLAUDE_CONFIG_DIR"), "message": message,
		}, "", "  ")
		_ = os.WriteFile(report, raw, 0o600)
	}
	transcript := os.Getenv("FAKE_CLAUDE_TRANSCRIPT")
	session := os.Getenv("FAKE_CLAUDE_SESSION")
	if transcript != "" {
		_ = os.MkdirAll(filepath.Dir(transcript), 0o700)
		user, _ := json.Marshal(map[string]any{
			"type": "user", "sessionId": session, "cwd": cwd, "version": "2.1.316",
			"message": map[string]any{"role": "user", "content": message},
		})
		assistant, _ := json.Marshal(map[string]any{
			"type": "assistant", "sessionId": session, "cwd": cwd, "version": "2.1.316",
			"message": map[string]any{"role": "assistant", "content": "已收到"},
		})
		_ = os.WriteFile(transcript, []byte(string(user)+"\n"+string(assistant)+"\n"), 0o600)
	}
	if os.Getenv("FAKE_CLAUDE_SKIP_STDOUT") == "" {
		out, _ := json.Marshal(map[string]any{
			"session_id": session, "is_error": false, "subtype": "success", "result": "已收到",
		})
		fmt.Print(string(out))
	}
	if delay := os.Getenv("FAKE_CLAUDE_SLEEP_MS"); delay != "" {
		ms, _ := strconv.Atoi(delay)
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
}
`

func buildFakeClaudeTarget(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fakeclaudetarget\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(fakeClaudeTargetSource), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "fake-claude-target"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake claude target: %v\n%s", err, out)
	}
	return bin
}

func claudeTargetRecord(t *testing.T, dataDir, workspace string) handoff.Record {
	t.Helper()
	return handoff.Record{
		ID:                   "ho-claude-target",
		Status:               handoff.StatusTargetCreating,
		SourceLineageID:      "lin-source",
		SourceTitle:          "实现交接绑定",
		SourceAgent:          "codex",
		SourceDeviceID:       "dev-source",
		SourceHead:           strings.Repeat("a", 64),
		CutID:                "cut-1",
		TargetAgent:          "claude",
		TargetDeviceID:       "dev-target",
		TargetCwd:            workspace,
		TargetLineageID:      "lin-target",
		SkillVersion:         strings.Repeat("b", 64),
		RedactionRuleVersion: "redact-v1",
		RedactionCount:       4,
	}
}

type claudeTargetFixture struct {
	dataDir    string
	home       string
	workspace  string
	sessionID  string
	transcript string
	reportPath string
	counter    string
	bin        string
}

func newClaudeTargetFixture(t *testing.T) claudeTargetFixture {
	t.Helper()
	sessionID := "33333333-3333-4333-8333-333333333333"
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "source.txt"), []byte("unchanged workspace"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	transcript := filepath.Join(home, "projects", claude.EncodeProjectDir(workspace), sessionID+".jsonl")
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "report.json")
	counter := filepath.Join(dir, "counter.txt")
	t.Setenv("FAKE_CLAUDE_TRANSCRIPT", transcript)
	t.Setenv("FAKE_CLAUDE_SESSION", sessionID)
	t.Setenv("FAKE_CLAUDE_REPORT", reportPath)
	t.Setenv("FAKE_CLAUDE_COUNTER", counter)
	return claudeTargetFixture{
		dataDir: t.TempDir(), home: home, workspace: workspace, sessionID: sessionID,
		transcript: transcript, reportPath: reportPath, counter: counter, bin: buildFakeClaudeTarget(t),
	}
}

func (f claudeTargetFixture) creator(body string) *claudeTargetCreator {
	return &claudeTargetCreator{
		dataDir: f.dataDir, claudeBin: f.bin, claudeHome: f.home,
		token: func() (string, bool) { return "token-1", true },
		summary: func(context.Context, string, string) (handoff.SummaryContent, error) {
			return handoff.SummaryContent{Body: body}, nil
		},
		environ: os.Environ,
	}
}

func TestClaudeTargetCreatorRunsReadOnlyCLIAndBindsTranscript(t *testing.T) {
	fixture := newClaudeTargetFixture(t)
	record := claudeTargetRecord(t, fixture.dataDir, fixture.workspace)
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	creator := fixture.creator(body)
	wantMessage := handoff.InjectionMessage(record, body)

	creation, err := creator.Create(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if creation.ThreadID != fixture.sessionID ||
		creation.NativeKey != sessions.Key(claude.Agent, fixture.sessionID) ||
		creation.CWD != fixture.workspace || creation.FileInstanceID == "" {
		t.Fatalf("creation = %+v", creation)
	}
	if filepath.Clean(creation.NativePath) != filepath.Clean(fixture.transcript) {
		t.Fatalf("native path = %q, want %q", creation.NativePath, fixture.transcript)
	}
	if creation.InjectedMessage != wantMessage || len(creation.Lines) == 0 || !creation.Recovered {
		t.Fatalf("creation evidence = %+v", creation)
	}
	wantHead, _ := handoff.HeadFromLines(creation.Lines)
	if creation.Head != wantHead {
		t.Fatalf("head = %+v, want %+v", creation.Head, wantHead)
	}
	if creation.TurnStatus != "completed" || !creation.FirstTurnCompleted {
		t.Fatalf("turn evidence = %+v", creation)
	}
	first, ok := handoff.FirstUserMessage(creation.Lines)
	if !ok || first != redact.Text(wantMessage) {
		t.Fatalf("first user message = %q", first)
	}

	raw, err := os.ReadFile(fixture.reportPath)
	if err != nil {
		t.Fatalf("read fake report: %v", err)
	}
	var report struct {
		Args      []string `json:"args"`
		CWD       string   `json:"cwd"`
		ConfigDir string   `json:"configDir"`
		Message   string   `json:"message"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(report.Args, " ")
	for _, want := range []string{
		"-p", "--output-format json", "--permission-mode plan",
		"--allowedTools=Read,Grep,Glob,LS",
		"--disallowedTools=Bash,Edit,Write,NotebookEdit",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args lack %q: %s", want, joined)
		}
	}
	if report.Message != wantMessage || report.CWD != fixture.workspace {
		t.Fatalf("report = %+v", report)
	}
	// The message must not be an argv element: the summary cap exceeds the
	// platform argument limits.
	if strings.Contains(joined, wantMessage) {
		t.Fatal("injection message was passed as an argument instead of stdin")
	}
	if !samePath(report.ConfigDir, fixture.home) {
		t.Fatalf("target home not used through CLAUDE_CONFIG_DIR: %q, want %q", report.ConfigDir, fixture.home)
	}
	// The source workspace must not be modified by target creation.
	source, _ := os.ReadFile(filepath.Join(fixture.workspace, "source.txt"))
	if string(source) != "unchanged workspace" {
		t.Fatal("target creation modified the workspace")
	}
}

func TestClaudeTargetCreatorReusesReceiptAndRecordedThread(t *testing.T) {
	fixture := newClaudeTargetFixture(t)
	record := claudeTargetRecord(t, fixture.dataDir, fixture.workspace)
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	creator := fixture.creator(body)

	if _, err := creator.Create(context.Background(), handoffengine.Task{Handoff: record}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	if _, err := creator.Create(context.Background(), handoffengine.Task{Handoff: record}); err != nil {
		t.Fatalf("second create: %v", err)
	}
	raw, _ := os.ReadFile(fixture.counter)
	if runs := strings.Count(string(raw), "run"); runs != 1 {
		t.Fatalf("cli ran %d times, want 1", runs)
	}

	// The Hub may already know the thread while the local receipt is gone.
	if err := os.RemoveAll(filepath.Join(fixture.dataDir, "handoff-targets")); err != nil {
		t.Fatal(err)
	}
	record.TargetThreadID = fixture.sessionID
	record.TargetNativePath = fixture.transcript
	creation, err := creator.Create(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("recorded thread create: %v", err)
	}
	if creation.ThreadID != fixture.sessionID {
		t.Fatalf("recorded thread = %+v", creation)
	}
	raw, _ = os.ReadFile(fixture.counter)
	if runs := strings.Count(string(raw), "run"); runs != 1 {
		t.Fatalf("recorded thread ran the cli again: %d", runs)
	}
}

func TestClaudeTargetCreatorRecoversPrintedSessionAfterTimeout(t *testing.T) {
	fixture := newClaudeTargetFixture(t)
	t.Setenv("FAKE_CLAUDE_SLEEP_MS", "5000")
	record := claudeTargetRecord(t, fixture.dataDir, fixture.workspace)
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	creator := fixture.creator(body)
	creator.timeout = 200 * time.Millisecond

	creation, err := creator.Create(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("create after timeout: %v", err)
	}
	if creation.ThreadID != fixture.sessionID || creation.NativePath == "" {
		t.Fatalf("creation = %+v", creation)
	}
	// The first turn did not finish, but the transcript is durable and the
	// identity must be reported so the Hub can bind it.
	if creation.TurnStatus != "timeout" || creation.FirstTurnCompleted {
		t.Fatalf("turn evidence = %+v", creation)
	}
	if !creation.Recovered {
		t.Fatal("timeout recovery did not prove the session is recoverable")
	}
}

func TestClaudeTargetCreatorScansTranscriptAfterTimeoutWithoutStdout(t *testing.T) {
	fixture := newClaudeTargetFixture(t)
	t.Setenv("FAKE_CLAUDE_SLEEP_MS", "5000")
	t.Setenv("FAKE_CLAUDE_SKIP_STDOUT", "1")
	record := claudeTargetRecord(t, fixture.dataDir, fixture.workspace)
	body := "## 主要请求和意图\n目标\n## 下一步建议\n继续"
	creator := fixture.creator(body)
	creator.timeout = 200 * time.Millisecond

	creation, err := creator.Create(context.Background(), handoffengine.Task{Handoff: record})
	if err != nil {
		t.Fatalf("create after silent timeout: %v", err)
	}
	if creation.ThreadID != fixture.sessionID || creation.NativePath == "" {
		t.Fatalf("creation = %+v", creation)
	}
	if creation.TurnStatus != "timeout" || creation.FirstTurnCompleted || !creation.Recovered {
		t.Fatalf("turn evidence = %+v", creation)
	}
}
