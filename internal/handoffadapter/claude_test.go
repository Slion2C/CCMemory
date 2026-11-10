package handoffadapter_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

const fakeClaudeSummarySource = `package main

import (
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	if report := os.Getenv("FAKE_CLAUDE_REPORT"); report != "" {
		cwd, _ := os.Getwd()
		payload := map[string]any{
			"args":      os.Args[1:],
			"cwd":       cwd,
			"configDir": os.Getenv("CLAUDE_CONFIG_DIR"),
		}
		raw, _ := json.MarshalIndent(payload, "", "  ")
		_ = os.WriteFile(report, raw, 0o600)
	}
	fmt.Print("## 主要请求和意图\n完成交接摘要\n" +
		"## 当前工作涉及的文件和代码片段\n源文件\n" +
		"## 所有用户消息\n请实现摘要\n" +
		"## 待办任务\n继续工作\n" +
		"## 正在的工作\n摘要\n" +
		"## 下一步建议\n确认摘要\n")
}
`

const fakeClaudeTargetSource = `package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func main() {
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
	out, _ := json.Marshal(map[string]any{
		"session_id": session, "is_error": false, "subtype": "success", "result": "已收到",
	})
	fmt.Print(string(out))
}
`

func buildFakeClaude(t *testing.T, module, source string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+module+"\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	name := module
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", module, err, out)
	}
	return bin
}

func fakeProbe(version string) func(context.Context, string, string, string) (agentstate.Target, error) {
	return func(context.Context, string, string, string) (agentstate.Target, error) {
		return agentstate.Target{AgentVersion: version, AuthReady: true}, nil
	}
}

func TestClaudeSourceRunsReadOnlySummaryAgainstIsolatedCut(t *testing.T) {
	fixture := newSourceFixture(t)
	bin := buildFakeClaude(t, "fakeclaudesummary", fakeClaudeSummarySource)
	reportPath := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("FAKE_CLAUDE_REPORT", reportPath)
	upload := &recordingUploader{}
	pipeline := handoffadapter.NewClaudeSource(
		handoffadapter.SourceConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: fixture.dataDir, Display: "Claude",
				Token: func() (string, bool) { return "ard_test", true },
			},
			Engine: fixture.engine,
			Upload: upload,
		},
		handoffadapter.ClaudeConfig{
			Bin: bin, Home: fixture.home, ProbeTarget: fakeProbe("2.1.316"),
		},
	)
	summary, err := pipeline.Summarize(context.Background(), sourceTask(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if summary.Bytes == 0 || upload.body == "" {
		t.Fatalf("summary = %+v, upload = %q", summary, upload.body)
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Args      []string `json:"args"`
		CWD       string   `json:"cwd"`
		ConfigDir string   `json:"configDir"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(report.Args, " ")
	for _, want := range []string{"--resume", fixture.sessionID, "--permission-mode plan", "--output-format text"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("claude args missing %q: %v", want, report.Args)
		}
	}
	if report.ConfigDir == "" || report.ConfigDir == fixture.home || !strings.Contains(report.ConfigDir, "handoff-summary") {
		t.Fatalf("claude ran outside isolated home: %q", report.ConfigDir)
	}
}

func TestClaudeTargetCreatesSessionAndBindsItsTranscript(t *testing.T) {
	workspace := t.TempDir()
	home := t.TempDir()
	sessionID := "33333333-3333-4333-8333-333333333333"
	transcript := filepath.Join(home, "projects", claude.EncodeProjectDir(workspace), sessionID+".jsonl")
	reportPath := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("FAKE_CLAUDE_TRANSCRIPT", transcript)
	t.Setenv("FAKE_CLAUDE_SESSION", sessionID)
	t.Setenv("FAKE_CLAUDE_REPORT", reportPath)
	bin := buildFakeClaude(t, "fakeclaudetarget", fakeClaudeTargetSource)

	record := targetRecord()
	record.TargetAgent = claude.Agent
	record.TargetCwd = workspace
	body := targetBody
	message := handoff.InjectionMessage(record, body)
	pipeline := handoffadapter.NewClaudeTarget(
		handoffadapter.TargetConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: t.TempDir(), Display: "Claude",
				Token: func() (string, bool) { return "ard_test", true },
			},
			Download: func(context.Context, string, string) (handoff.SummaryContent, error) {
				return handoff.SummaryContent{Body: body}, nil
			},
		},
		handoffadapter.ClaudeConfig{
			Bin: bin, Home: home, ProbeTarget: fakeProbe("2.1.316"),
		},
	)
	creation, err := pipeline.CreateTarget(context.Background(), targetTask(record))
	if err != nil {
		t.Fatal(err)
	}
	if creation.ThreadID != sessionID || creation.NativeKey != sessions.Key(claude.Agent, sessionID) {
		t.Fatalf("creation = %+v", creation)
	}
	if creation.InjectedMessage != message || !creation.Recovered {
		t.Fatalf("injection/recovery = %+v", creation)
	}
	if first, ok := handoff.FirstUserMessage(creation.Lines); !ok || first != message {
		t.Fatalf("first user message = %q", first)
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Args    []string `json:"args"`
		Message string   `json:"message"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	if report.Message != message {
		t.Fatalf("prompt did not travel through stdin: %q", report.Message)
	}
	if joined := strings.Join(report.Args, " "); !strings.Contains(joined, "--output-format json") ||
		!strings.Contains(joined, "--permission-mode plan") {
		t.Fatalf("claude target args = %v", report.Args)
	}
}
