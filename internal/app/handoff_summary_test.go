package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	claude "agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/sessions"
)

const fakeClaudeSource = `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

func main() {
	report := os.Getenv("FAKE_CLAUDE_REPORT")
	if report != "" {
		cwd, _ := os.Getwd()
		payload := map[string]any{
			"args":      os.Args[1:],
			"cwd":       cwd,
			"configDir": os.Getenv("CLAUDE_CONFIG_DIR"),
			"secret":    os.Getenv("AGENTREPO_FAKE_SECRET"),
		}
		raw, _ := json.MarshalIndent(payload, "", "  ")
		_ = os.WriteFile(report, raw, 0o600)
	}
	switch os.Getenv("FAKE_CLAUDE_MODE") {
	case "empty":
		return
	case "sleep":
		time.Sleep(10 * time.Second)
		return
	case "invalid":
		fmt.Print("不是六段摘要")
		return
	case "omit_users":
		fmt.Print("## 主要请求和意图\n完成交接摘要\n" +
			"## 当前工作涉及的文件和代码片段\n源文件\n" +
			"## 所有用户消息\n用户原文被概括\n" +
			"## 待办任务\n继续工作\n" +
			"## 正在的工作\n摘要\n" +
			"## 下一步建议\n确认摘要\n")
		return
	}
	fmt.Print("## 主要请求和意图\n完成交接摘要 sk-ant-12345678901234567890\n" +
		"## 当前工作涉及的文件和代码片段\n源文件 " + os.Getenv("AGENTREPO_FAKE_SECRET") + "\n" +
		"## 所有用户消息\n请实现摘要\n" +
		"## 待办任务\n继续工作\n" +
		"## 正在的工作\n摘要\n" +
		"## 下一步建议\n确认摘要\n")
}
`

func buildFakeClaude(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fakeclaude\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(fakeClaudeSource), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "fake-claude"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake claude: %v\n%s", err, out)
	}
	return bin
}

type summaryFixture struct {
	dataDir   string
	workspace string
	home      string
	sessionID string
	handoffID string
	cutID     string
	cutDir    string
}

func newSummaryFixture(t *testing.T, handoffID string, attempt int) summaryFixture {
	t.Helper()
	dataDir := t.TempDir()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "source.txt"), []byte("unchanged workspace"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	sessionID := "11111111-1111-1111-1111-111111111111"
	project := claude.EncodeProjectDir(workspace)
	mainPath := filepath.Join(home, "projects", project, sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"type":"user","sessionId":"` + sessionID + `","cwd":"` + jsonEscape(workspace) + `","version":"2.1.316","message":{"role":"user","content":"请实现摘要"}}`,
		`{"type":"assistant","sessionId":"` + sessionID + `","cwd":"` + jsonEscape(workspace) + `","version":"2.1.316","message":{"role":"assistant","content":"已完成"}}`,
		"",
	}, "\n")
	if err := os.WriteFile(mainPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	cutDir := filepath.Join(dataDir, "handoff-cuts", snapshotDirName(handoffID, attempt))
	if err := os.MkdirAll(filepath.Join(cutDir, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	engine := agentstate.New(claude.State{})
	session := sessions.Session{
		Key: sessions.Key(claude.Agent, sessionID), ID: sessionID, Agent: claude.Agent,
		CWD: workspace, File: mainPath, Home: home,
	}
	result, err := engine.Export(context.Background(), session, func(_ context.Context, path, kind string) (string, error) {
		digest, err := agentstate.HashFile(path)
		if err != nil {
			return "", err
		}
		destination := filepath.Join(cutDir, "objects", digest)
		if kind == agentstate.KindManifest {
			destination = filepath.Join(cutDir, "manifest.json")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return "", err
		}
		return digest, os.WriteFile(destination, raw, 0o600)
	})
	if err != nil {
		t.Fatalf("export snapshot: %v", err)
	}
	cut := map[string]any{
		"handoffId": handoffID, "cutId": result.ManifestSHA256,
		"sourceHead": strings.Repeat("a", 64), "sourceAdapter": result.Manifest.CLIVersion,
	}
	raw, _ := json.MarshalIndent(cut, "", "  ")
	if err := os.WriteFile(filepath.Join(cutDir, "cut.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return summaryFixture{
		dataDir: dataDir, workspace: workspace, home: home,
		sessionID: sessionID, handoffID: handoffID, cutID: result.ManifestSHA256, cutDir: cutDir,
	}
}

func jsonEscape(value string) string {
	raw, _ := json.Marshal(value)
	return strings.Trim(string(raw), `"`)
}

type recordingUploader struct {
	body   string
	digest handoff.SummaryDigest
}

func (r *recordingUploader) UploadHandoffSummary(_ context.Context, token, id string, body []byte) (handoff.SummaryDigest, error) {
	if token != "ard_test" {
		return handoff.SummaryDigest{}, errors.New("unexpected token")
	}
	r.body = string(body)
	sum := sha256.Sum256(body)
	r.digest = handoff.SummaryDigest{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(body))}
	return r.digest, nil
}

func newSummarizer(fixture summaryFixture, bin string, upload *recordingUploader) *handoffSummarizer {
	return &handoffSummarizer{
		dataDir: fixture.dataDir, claudeBin: bin,
		engine: agentstate.New(claude.State{}), upload: upload,
		token: func() (string, bool) { return "ard_test", true },
	}
}

func summaryTask(fixture summaryFixture, attempt int) handoffengine.Task {
	return handoffengine.Task{Handoff: handoff.Record{
		ID: fixture.handoffID, Status: handoff.StatusSummarizing, Attempt: attempt,
		SourceLineageID: "lin-source", SourceAgent: "claude", SourceDeviceID: "dev-source",
		SourceCWD: fixture.workspace, CutID: fixture.cutID,
		TargetAgent: "codex", TargetDeviceID: "dev-target", TargetCwd: fixture.workspace,
	}}
}

func TestSummarizerRunsIsolatedClaudeAndRedacts(t *testing.T) {
	bin := buildFakeClaude(t)
	fixture := newSummaryFixture(t, "ho-test", 0)
	transcriptPath := filepath.Join(fixture.home, "projects", claude.EncodeProjectDir(fixture.workspace), fixture.sessionID+".jsonl")
	beforeTranscript, _ := os.ReadFile(transcriptPath)
	beforeWorkspace, _ := os.ReadFile(filepath.Join(fixture.workspace, "source.txt"))

	reportPath := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("FAKE_CLAUDE_REPORT", reportPath)
	t.Setenv("AGENTREPO_FAKE_SECRET", "super-secret-value")
	upload := &recordingUploader{}
	summarizer := newSummarizer(fixture, bin, upload)

	summary, err := summarizer.Summarize(context.Background(), summaryTask(fixture, 0))
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if !summary.Valid() {
		t.Fatalf("summary metadata invalid: %+v", summary)
	}
	if summary.SHA256 != upload.digest.SHA256 || summary.Bytes != upload.digest.Bytes {
		t.Fatalf("metadata does not match upload: %+v vs %+v", summary, upload.digest)
	}
	if summary.SkillVersion != handoff.EmbeddedSummarySkillVersion() {
		t.Fatalf("skill version = %q", summary.SkillVersion)
	}
	if summary.RedactionCount < 2 || summary.TokensEstimated <= 0 {
		t.Fatalf("redaction/token metadata = %+v", summary)
	}
	if err := handoff.ValidateSummary(upload.body); err != nil {
		t.Fatalf("uploaded body structure: %v", err)
	}
	for _, secret := range []string{"sk-ant-12345678901234567890", "super-secret-value"} {
		if strings.Contains(upload.body, secret) {
			t.Fatalf("uploaded body still contains %q: %s", secret, upload.body)
		}
	}
	if !strings.Contains(upload.body, "[REDACTED:TOKEN]") || !strings.Contains(upload.body, "[REDACTED:ENV]") {
		t.Fatalf("redaction markers missing: %s", upload.body)
	}

	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read fake report: %v", err)
	}
	var report struct {
		Args      []string `json:"args"`
		CWD       string   `json:"cwd"`
		ConfigDir string   `json:"configDir"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode fake report: %v", err)
	}
	joined := strings.Join(report.Args, " ")
	for _, want := range []string{"--resume " + fixture.sessionID, "--print", "--permission-mode plan", "--disallowedTools"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args lack %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "--append-system-prompt") {
		t.Fatalf("summary must not rely on --append-system-prompt with --resume: %s", joined)
	}
	if len(report.Args) == 0 || !strings.Contains(report.Args[len(report.Args)-1], "## 主要请求和意图") {
		t.Fatalf("summary prompt does not carry the skill contract: %#v", report.Args)
	}
	if report.CWD != fixture.workspace {
		t.Fatalf("cwd = %q, want %q", report.CWD, fixture.workspace)
	}
	if report.ConfigDir == "" || report.ConfigDir == fixture.home || !strings.Contains(report.ConfigDir, "handoff-summary") {
		t.Fatalf("config dir is not isolated: %q", report.ConfigDir)
	}

	afterTranscript, _ := os.ReadFile(transcriptPath)
	afterWorkspace, _ := os.ReadFile(filepath.Join(fixture.workspace, "source.txt"))
	if string(beforeTranscript) != string(afterTranscript) {
		t.Fatal("source native transcript changed")
	}
	if string(beforeWorkspace) != string(afterWorkspace) {
		t.Fatal("source workspace changed")
	}
}

func TestSummarizerReusesSnapshotByCutIDAfterRegenerate(t *testing.T) {
	bin := buildFakeClaude(t)
	fixture := newSummaryFixture(t, "ho-reuse", 0)
	// A stale attempt directory with a different cut must not win.
	stale := filepath.Join(fixture.dataDir, "handoff-cuts", snapshotDirName("ho-reuse", 1))
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "cut.json"), []byte(`{"handoffId":"ho-reuse","cutId":"other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("FAKE_CLAUDE_REPORT", reportPath)
	t.Setenv("AGENTREPO_FAKE_SECRET", "")
	upload := &recordingUploader{}
	summarizer := newSummarizer(fixture, bin, upload)

	task := summaryTask(fixture, 4) // Attempt advanced; CutID is unchanged.
	if _, err := summarizer.Summarize(context.Background(), task); err != nil {
		t.Fatalf("summarize with regenerated attempt: %v", err)
	}
	if _, err := os.Stat(reportPath); err != nil {
		t.Fatalf("claude did not run from the cut-id snapshot: %v", err)
	}
}

func TestSummarizerMapsTimeoutEmptyAndInvalid(t *testing.T) {
	bin := buildFakeClaude(t)
	cases := []struct {
		mode string
		want error
	}{
		{"empty", handoffengine.ErrSummarizeEmpty},
		{"invalid", handoff.ErrSummaryInvalid},
		{"omit_users", handoff.ErrSummaryInvalid},
		{"sleep", handoffengine.ErrSummarizeTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			fixture := newSummaryFixture(t, "ho-"+tc.mode, 0)
			t.Setenv("FAKE_CLAUDE_MODE", tc.mode)
			t.Setenv("FAKE_CLAUDE_REPORT", "")
			t.Setenv("AGENTREPO_FAKE_SECRET", "")
			summarizer := newSummarizer(fixture, bin, &recordingUploader{})
			if tc.mode == "sleep" {
				summarizer.timeout = 100 * time.Millisecond
			}
			_, err := summarizer.Summarize(context.Background(), summaryTask(fixture, 0))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
