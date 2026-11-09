package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/sessions"
)

const codexSummarySessionID = "22222222-2222-4222-8222-222222222222"

func codexSummaryTranscript(workspace string) string {
	cwd, _ := json.Marshal(workspace)
	meta := `{"timestamp":"2026-11-09T00:00:00Z","type":"session_meta","payload":{"id":"` + codexSummarySessionID +
		`","cwd":` + string(cwd) + `,"cli_version":"0.166.0","originator":"codex_cli_rs","source":"cli"}}`
	turn := `{"timestamp":"2026-11-09T00:00:01Z","type":"turn_context","payload":{"cwd":` + string(cwd) + `}}`
	user := `{"timestamp":"2026-11-09T00:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"请实现摘要"}]}}`
	assistant := `{"timestamp":"2026-11-09T00:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"已完成"}]}}`
	return strings.Join([]string{meta, turn, user, assistant}, "\n") + "\n"
}

func newCodexSummaryFixture(t *testing.T, handoffID string) summaryFixture {
	t.Helper()
	dataDir := t.TempDir()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "source.txt"), []byte("unchanged workspace"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	mainPath := filepath.Join(home, "sessions", "2026", "11", "09",
		"rollout-2026-11-09T00-00-00-"+codexSummarySessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte(codexSummaryTranscript(workspace)), 0o600); err != nil {
		t.Fatal(err)
	}

	cutDir := filepath.Join(dataDir, "handoff-cuts", snapshotDirName(handoffID, 0))
	if err := os.MkdirAll(filepath.Join(cutDir, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	engine := agentstate.New(codex.State{})
	session := sessions.Session{
		Key: sessions.Key(codex.CodexAgent, codexSummarySessionID), ID: codexSummarySessionID,
		Agent: codex.CodexAgent, CWD: workspace, File: mainPath, Home: home,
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
		t.Fatalf("export codex snapshot: %v", err)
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
		sessionID: codexSummarySessionID, handoffID: handoffID, cutID: result.ManifestSHA256, cutDir: cutDir,
	}
}

type fakeSummaryCodex struct {
	home     string
	req      appserver.ResumeTurnRequest
	result   appserver.ResumeTurnResult
	err      error
	probed   bool
	restored int
}

func (f *fakeSummaryCodex) Probe(context.Context, string) (appserver.Capabilities, error) {
	f.probed = true
	return appserver.Capabilities{Version: "0.166.0"}, nil
}

func (f *fakeSummaryCodex) ResumeTurn(_ context.Context, req appserver.ResumeTurnRequest) (appserver.ResumeTurnResult, error) {
	f.req = req
	_ = filepath.WalkDir(filepath.Join(f.home, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "rollout-") && strings.HasSuffix(entry.Name(), ".jsonl") {
			f.restored++
		}
		return nil
	})
	return f.result, f.err
}

func codexSummaryTask(fixture summaryFixture) handoffengine.Task {
	return handoffengine.Task{Handoff: handoff.Record{
		ID: fixture.handoffID, Status: handoff.StatusSummarizing, Attempt: 0,
		SourceLineageID: "lin-source", SourceAgent: "codex", SourceDeviceID: "dev-source",
		SourceCWD: fixture.workspace, CutID: fixture.cutID,
		TargetAgent: "claude", TargetDeviceID: "dev-target", TargetCwd: fixture.workspace,
	}}
}

func newCodexSummarizer(fixture summaryFixture, fake *fakeSummaryCodex, upload *recordingUploader) *codexSummarizer {
	sourceHome := filepath.Join(fixture.dataDir, "source-codex-home")
	if err := os.MkdirAll(sourceHome, 0o700); err != nil {
		panic(err)
	}
	return &codexSummarizer{
		dataDir:   fixture.dataDir,
		codexHome: sourceHome,
		engine:    agentstate.New(codex.State{}),
		upload:    upload,
		token:     func() (string, bool) { return "ard_test", true },
		environ:   func() []string { return nil },
		newClient: func(home string) (handoffSummaryCodex, error) {
			fake.home = home
			return fake, nil
		},
	}
}

const validCodexSummaryBody = "## 主要请求和意图\n完成交接摘要\n" +
	"## 当前工作涉及的文件和代码片段\n源文件\n" +
	"## 所有用户消息\n请实现摘要\n" +
	"## 待办任务\n继续工作\n" +
	"## 正在的工作\n摘要\n" +
	"## 下一步建议\n确认摘要\n"

func TestCodexSummarizerRestoresCutAndResumesThread(t *testing.T) {
	fixture := newCodexSummaryFixture(t, "ho-codex")
	mainPath := filepath.Join(fixture.home, "sessions", "2026", "11", "09",
		"rollout-2026-11-09T00-00-00-"+fixture.sessionID+".jsonl")
	before, _ := os.ReadFile(mainPath)
	beforeWorkspace, _ := os.ReadFile(filepath.Join(fixture.workspace, "source.txt"))

	fake := &fakeSummaryCodex{result: appserver.ResumeTurnResult{
		TurnID: "turn-1", TurnStatus: "completed", Text: validCodexSummaryBody,
	}}
	upload := &recordingUploader{}
	summarizer := newCodexSummarizer(fixture, fake, upload)
	summary, err := summarizer.Summarize(context.Background(), codexSummaryTask(fixture))
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if !summary.Valid() || summary.SkillVersion != handoff.EmbeddedSummarySkillVersion() {
		t.Fatalf("summary = %+v", summary)
	}
	if fake.req.ThreadID != fixture.sessionID || fake.req.CWD != fixture.workspace {
		t.Fatalf("resume request = %+v", fake.req)
	}
	if !strings.Contains(fake.req.Message, "严格按上述六段结构") || !strings.Contains(fake.req.Message, "## 主要请求和意图") {
		t.Fatalf("摘要指令未携带技能：%s", fake.req.Message)
	}
	if fake.home == "" || fake.home == fixture.home || !strings.Contains(fake.home, "handoff-summary") {
		t.Fatalf("恢复没有使用隔离 CODEX_HOME：%q", fake.home)
	}
	if fake.restored == 0 {
		t.Fatalf("隔离 home 中没有恢复的 rollout（%q）", fake.home)
	}
	if err := handoff.ValidateSummary(upload.body); err != nil {
		t.Fatalf("uploaded body: %v", err)
	}
	after, _ := os.ReadFile(mainPath)
	afterWorkspace, _ := os.ReadFile(filepath.Join(fixture.workspace, "source.txt"))
	if string(before) != string(after) || string(beforeWorkspace) != string(afterWorkspace) {
		t.Fatal("源原生会话或工作区被修改")
	}
}

func TestCodexSummarizerMapsFailures(t *testing.T) {
	cases := []struct {
		name   string
		fake   *fakeSummaryCodex
		upload *recordingUploader
		want   error
	}{
		{
			name: "omitted user message",
			fake: &fakeSummaryCodex{result: appserver.ResumeTurnResult{Text: strings.Replace(validCodexSummaryBody, "请实现摘要", "概括", 1)}},
			want: handoff.ErrSummaryInvalid,
		},
		{
			name: "empty answer",
			fake: &fakeSummaryCodex{result: appserver.ResumeTurnResult{Text: "  "}},
			want: handoffengine.ErrSummarizeEmpty,
		},
		{
			name: "timeout without text",
			fake: &fakeSummaryCodex{err: appserver.ErrTimeout},
			want: handoffengine.ErrSummarizeTimeout,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newCodexSummaryFixture(t, "ho-"+strings.ReplaceAll(tc.name, " ", "-"))
			summarizer := newCodexSummarizer(fixture, tc.fake, &recordingUploader{})
			if _, err := summarizer.Summarize(context.Background(), codexSummaryTask(fixture)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
