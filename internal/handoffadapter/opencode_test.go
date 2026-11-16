package handoffadapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/opencode"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/handoffhub"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/redact"
)

const fakeOpenCodeSource = `package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type invocation struct {
	Args     []string ` + "`json:\"args\"`" + `
	CWD      string   ` + "`json:\"cwd\"`" + `
	StdinLen int      ` + "`json:\"stdinLen\"`" + `
	XDGData  string   ` + "`json:\"xdgData\"`" + `
}

func logCall(args []string, stdinLen int) {
	logPath := os.Getenv("FAKE_OPENCODE_LOG")
	if logPath == "" {
		return
	}
	cwd, _ := os.Getwd()
	line, _ := json.Marshal(invocation{
		Args:     args,
		CWD:      cwd,
		StdinLen: stdinLen,
		XDGData:  os.Getenv("XDG_DATA_HOME"),
	})
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
}

func argValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func main() {
	args := os.Args[1:]
	stdinBytes, _ := io.ReadAll(os.Stdin)
	logCall(args, len(stdinBytes))

	if len(args) == 1 && args[0] == "--version" {
		ver := os.Getenv("FAKE_OPENCODE_VERSION")
		if ver == "" {
			ver = "2.3.0"
		}
		fmt.Println(ver)
		return
	}
	if len(args) >= 2 && args[0] == "auth" && args[1] == "list" {
		auth := os.Getenv("FAKE_OPENCODE_AUTH")
		if auth == "" {
			auth = ` + "`" + `[{"id":"openai","connections":[{"type":"credential"}]}]` + "`" + `
		}
		fmt.Print(auth)
		return
	}
	if len(args) >= 4 && args[0] == "api" && args[1] == "--standalone" && args[2] == "GET" {
		apiPath := args[3]
		if stateDir := os.Getenv("FAKE_OPENCODE_STATE_DIR"); stateDir != "" {
			prefix := "/api/experimental/session/"
			suffix := "/export"
			if strings.HasPrefix(apiPath, prefix) && strings.HasSuffix(apiPath, suffix) {
				id := strings.TrimSuffix(strings.TrimPrefix(apiPath, prefix), suffix)
				raw, err := os.ReadFile(filepath.Join(stateDir, id+".json"))
				if err == nil {
					_, _ = os.Stdout.Write(raw)
					return
				}
			}
		}
		if raw := os.Getenv("FAKE_OPENCODE_EXPORT"); raw != "" {
			fmt.Print(raw)
			return
		}
		fmt.Fprintln(os.Stderr, "HTTP 404 Not Found")
		os.Exit(1)
	}
	if slices.Contains(args, "session") && slices.Contains(args, "delete") {
		if os.Getenv("FAKE_OPENCODE_DELETE_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "delete failed")
			os.Exit(1)
		}
		return
	}
	if len(args) > 0 && args[0] == "run" {
		switch os.Getenv("FAKE_OPENCODE_MODE") {
		case "sleep":
			if sid := argValue(args, "--session"); sid != "" && os.Getenv("FAKE_OPENCODE_SAVE_ON_FAIL") == "1" {
				saveCreated(sid, args[len(args)-1])
			}
			time.Sleep(5 * time.Second)
			return
		case "oversize":
			chunk := map[string]any{
				"type":      "text",
				"sessionID": "ses_fork_oversize",
				"part":      map[string]any{"type": "text", "text": strings.Repeat("x", 1024)},
			}
			line, _ := json.Marshal(chunk)
			for i := 0; i < 4; i++ {
				fmt.Println(string(line))
			}
			return
		case "fail_turn":
			if sid := argValue(args, "--session"); sid != "" {
				if os.Getenv("FAKE_OPENCODE_SAVE_ON_FAIL") == "1" {
					saveCreated(sid, args[len(args)-1])
				}
				ev, _ := json.Marshal(map[string]any{"type": "step_start", "sessionID": sid})
				fmt.Println(string(ev))
			}
			fmt.Fprintln(os.Stderr, "provider error")
			os.Exit(1)
		}

		if sid := argValue(args, "--session"); sid != "" && os.Getenv("FAKE_OPENCODE_STATE_DIR") != "" {
			saveCreated(sid, args[len(args)-1])
		}
		if stream := os.Getenv("FAKE_OPENCODE_STREAM"); stream != "" {
			if sid := argValue(args, "--session"); sid != "" {
				stream = strings.ReplaceAll(stream, "__SESSION__", sid)
			}
			fmt.Print(stream)
			return
		}
		sid := argValue(args, "--session")
		if sid == "" {
			sid = "ses_default01"
		}
		ev1, _ := json.Marshal(map[string]any{"type": "step_start", "sessionID": sid})
		ev2, _ := json.Marshal(map[string]any{"type": "idle", "sessionID": sid, "outcome": "succeeded"})
		fmt.Println(string(ev1))
		fmt.Println(string(ev2))
		return
	}
	fmt.Fprintf(os.Stderr, "unexpected args: %v\n", args)
	os.Exit(2)
}

func saveCreated(sid, message string) {
	stateDir := os.Getenv("FAKE_OPENCODE_STATE_DIR")
	if stateDir == "" {
		return
	}
	cwd, _ := os.Getwd()
	if override := os.Getenv("FAKE_OPENCODE_EXPORT_CWD"); override != "" {
		cwd = override
	}
	env := map[string]any{
		"data": map[string]any{
			"info": map[string]any{
				"id":       sid,
				"title":    "Target Handoff",
				"time":     map[string]any{"created": 1700000000000, "updated": 1700000001000},
				"location": map[string]any{"directory": filepath.ToSlash(cwd)},
			},
			"messages": []map[string]any{
				{
					"id":   "msg_user_1",
					"type": "user",
					"time": map[string]any{"created": 1700000000100},
					"text": message,
				},
				{
					"id":      "msg_asst_1",
					"type":    "assistant",
					"time":    map[string]any{"created": 1700000000200, "completed": 1700000000300},
					"content": []map[string]any{{"type": "text", "text": "已收到"}},
				},
			},
		},
	}
	raw, _ := json.Marshal(env)
	_ = os.MkdirAll(stateDir, 0o700)
	_ = os.WriteFile(filepath.Join(stateDir, sid+".json"), raw, 0o600)
}
`

func buildFakeOpenCodeBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fakeopencode\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(fakeOpenCodeSource), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "opencode"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake opencode: %v\n%s", err, out)
	}
	return bin
}

type fakeInvocation struct {
	Args     []string `json:"args"`
	CWD      string   `json:"cwd"`
	StdinLen int      `json:"stdinLen"`
	XDGData  string   `json:"xdgData"`
}

func readFakeInvocations(t *testing.T, logPath string) []fakeInvocation {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake log: %v", err)
	}
	var out []fakeInvocation
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var inv fakeInvocation
		if err := json.Unmarshal([]byte(line), &inv); err != nil {
			t.Fatalf("decode fake log line %q: %v", line, err)
		}
		out = append(out, inv)
	}
	return out
}

func newOpenCodeSourceFixture(t *testing.T, workspace, sessionID string) (dataDir, cutID string, engine *agentstate.Engine) {
	t.Helper()
	dataDir = t.TempDir()
	handoffID := "ho-opencode-src"
	store := handoffadapter.CutStore{DataDir: dataDir}
	cutDir := store.Dir(handoffID, 1)
	if err := os.MkdirAll(cutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := agentstate.Manifest{
		Format:          agentstate.ManifestFormat,
		Agent:           opencode.Agent,
		CLIVersion:      "2.3.0",
		NativeSessionID: sessionID,
		SessionKey:      sessions.Key(opencode.Agent, sessionID),
		SourceOS:        runtime.GOOS,
		SourceCWD:       workspace,
		Files: []agentstate.File{{
			Path:   "package.json",
			Kind:   agentstate.KindOpaque,
			SHA256: strings.Repeat("a", 64),
		}},
		CreatedAt: time.Now().UTC(),
	}
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	manifestJSON = append(manifestJSON, '\n')
	if err := os.WriteFile(filepath.Join(cutDir, "manifest.json"), manifestJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := agentstate.HashFile(filepath.Join(cutDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(cutDir, handoffadapter.Cut{
		HandoffID:       handoffID,
		CutID:           digest,
		SourceHead:      strings.Repeat("b", 64),
		SourceAdapter:   "2.3.0",
		SourceAgent:     opencode.Agent,
		NativeSessionID: sessionID,
	}); err != nil {
		t.Fatal(err)
	}
	return dataDir, digest, agentstate.New(opencode.State{})
}

func TestOpenCodeSourceProbe(t *testing.T) {
	bin := buildFakeOpenCodeBinary(t)
	home := t.TempDir()
	task := handoffengine.Task{Handoff: handoff.Record{SourceAgent: opencode.Agent}}

	t.Run("ready_in_range", func(t *testing.T) {
		src := handoffadapter.NewOpenCodeSource(
			handoffadapter.SourceConfig{DeviceConfig: handoffadapter.DeviceConfig{DataDir: t.TempDir(), Display: "OpenCode"}},
			handoffadapter.OpenCodeConfig{
				Bin: bin, Home: home,
				Environ: func() []string {
					return []string{
						"FAKE_OPENCODE_VERSION=2.3.5",
						`FAKE_OPENCODE_AUTH=[{"id":"openai","connections":[{"type":"credential"}]}]`,
					}
				},
			},
		)
		if outcome := src.Probe(context.Background(), task); !outcome.Passed {
			t.Fatalf("probe failed: %+v", outcome)
		}
	})

	t.Run("version_out_of_range", func(t *testing.T) {
		for _, ver := range []string{"2.2.9", "2.4.0"} {
			t.Run(ver, func(t *testing.T) {
				src := handoffadapter.NewOpenCodeSource(
					handoffadapter.SourceConfig{DeviceConfig: handoffadapter.DeviceConfig{DataDir: t.TempDir(), Display: "OpenCode"}},
					handoffadapter.OpenCodeConfig{
						Bin: bin, Home: home,
						Environ: func() []string {
							return []string{
								"FAKE_OPENCODE_VERSION=" + ver,
								`FAKE_OPENCODE_AUTH=[{"id":"openai","connections":[{"type":"credential"}]}]`,
							}
						},
					},
				)
				outcome := src.Probe(context.Background(), task)
				if outcome.Passed || !strings.Contains(outcome.Message, "版本或协议不受支持") {
					t.Fatalf("ver=%s probe = %+v, want unsupported version failure", ver, outcome)
				}
			})
		}
	})

	t.Run("auth_missing", func(t *testing.T) {
		src := handoffadapter.NewOpenCodeSource(
			handoffadapter.SourceConfig{DeviceConfig: handoffadapter.DeviceConfig{DataDir: t.TempDir(), Display: "OpenCode"}},
			handoffadapter.OpenCodeConfig{
				Bin: bin, Home: home,
				Environ: func() []string {
					return []string{
						"FAKE_OPENCODE_VERSION=2.3.0",
						"FAKE_OPENCODE_AUTH=[]",
					}
				},
			},
		)
		outcome := src.Probe(context.Background(), task)
		if outcome.Passed || !strings.Contains(outcome.Message, "未配置可用认证") {
			t.Fatalf("missing auth probe = %+v", outcome)
		}
	})
}

func TestOpenCodeSourceSummarizeUsesLiveStoreAndDeletesFork(t *testing.T) {
	bin := buildFakeOpenCodeBinary(t)
	home := t.TempDir()
	workspace := t.TempDir()
	sessionID := "ses_source01"
	forkID := "ses_fork99"
	dataDir, cutID, engine := newOpenCodeSourceFixture(t, workspace, sessionID)
	logPath := filepath.Join(t.TempDir(), "invocations.jsonl")

	exportJSON, _ := json.Marshal(map[string]any{
		"data": map[string]any{
			"info": map[string]any{
				"id":       sessionID,
				"location": map[string]any{"directory": filepath.ToSlash(workspace)},
			},
			"messages": []map[string]any{
				{"id": "m1", "type": "user", "text": "请实现摘要"},
				{"id": "m2", "type": "assistant", "content": []map[string]any{{"type": "text", "text": "已完成"}}},
			},
		},
	})

	streamLines := strings.Join([]string{
		`{"type":"step_start","sessionID":"` + forkID + `"}`,
		`{"type":"reasoning","sessionID":"` + forkID + `","part":{"type":"reasoning","text":"ignored reasoning"}}`,
		`{"type":"tool_use","sessionID":"` + forkID + `","part":{"type":"tool","text":"ignored tool"}}`,
		`{"type":"text","sessionID":"` + forkID + `","part":{"type":"text","text":"## 主要请求和意图\n目标\n## 当前工作涉及的文件和代码片段\n文件"}}`,
		`{"type":"text","sessionID":"` + forkID + `","part":{"type":"text","text":"## 所有用户消息\n请实现摘要\n## 待办任务\n继续\n## 正在的工作\n摘要\n## 下一步建议\n确认"}}`,
		`{"type":"step_finish","sessionID":"` + forkID + `","part":{"type":"step-finish","reason":"stop"}}`,
		`{"type":"idle","sessionID":"` + forkID + `","outcome":"succeeded"}`,
		"",
	}, "\n")

	for _, deleteFail := range []string{"0", "1"} {
		name := "delete_ok"
		if deleteFail == "1" {
			name = "delete_fail_is_best_effort"
		}
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(logPath)
			upload := &recordingUploader{}
			env := []string{
				"FAKE_OPENCODE_LOG=" + logPath,
				"FAKE_OPENCODE_EXPORT=" + string(exportJSON),
				"FAKE_OPENCODE_STREAM=" + streamLines,
				"FAKE_OPENCODE_DELETE_FAIL=" + deleteFail,
			}
			src := handoffadapter.NewOpenCodeSource(
				handoffadapter.SourceConfig{
					DeviceConfig: handoffadapter.DeviceConfig{
						DataDir: dataDir,
						Display: "OpenCode",
						Token:   func() (string, bool) { return "ard_test", true },
						Environ: func() []string { return env },
					},
					Engine: engine,
					Upload: upload,
					Skill:  func() []byte { return []byte("# 摘要技能") },
				},
				handoffadapter.OpenCodeConfig{Bin: bin, Home: home, Environ: func() []string { return env }},
			)
			task := handoffengine.Task{Handoff: handoff.Record{
				ID: "ho-opencode-src", Status: handoff.StatusSummarizing, Attempt: 1,
				SourceAgent: opencode.Agent, SourceCWD: workspace, CutID: cutID,
				TargetAgent: "claude", TargetCwd: workspace,
			}}
			summary, err := src.Summarize(context.Background(), task)
			if err != nil {
				t.Fatalf("Summarize failed: %v", err)
			}
			if summary.SHA256 == "" || summary.Bytes == 0 {
				t.Fatalf("unexpected summary metadata: %+v", summary)
			}
			if strings.Contains(upload.body, "ignored reasoning") || strings.Contains(upload.body, "ignored tool") {
				t.Fatalf("summary leaked reasoning or tool event: %s", upload.body)
			}

			calls := readFakeInvocations(t, logPath)
			if len(calls) != 3 {
				t.Fatalf("calls = %d, want 3 (export, run, delete): %+v", len(calls), calls)
			}
			runCall := calls[1]
			if !slices.Contains(runCall.Args, "--standalone") ||
				!slices.Contains(runCall.Args, "--fork") ||
				!slices.Contains(runCall.Args, "--archived") ||
				!slices.Contains(runCall.Args, "--session") ||
				!slices.Contains(runCall.Args, sessionID) {
				t.Fatalf("run args missing required flags: %v", runCall.Args)
			}
			for _, forbidden := range []string{"--yolo", "--dangerously-skip-permissions", "--auto"} {
				if slices.Contains(runCall.Args, forbidden) {
					t.Fatalf("run args passed forbidden flag %q: %v", forbidden, runCall.Args)
				}
			}
			if runCall.StdinLen != 0 {
				t.Fatalf("run stdinLen = %d, want 0 (closed)", runCall.StdinLen)
			}
			delCall := calls[2]
			if !slices.Contains(delCall.Args, "session") || !slices.Contains(delCall.Args, "delete") || !slices.Contains(delCall.Args, forkID) {
				t.Fatalf("delete call args = %v, want session delete %s", delCall.Args, forkID)
			}
		})
	}
}

func TestOpenCodeSourceSummarizeMapsTimeoutAndOutputLimit(t *testing.T) {
	bin := buildFakeOpenCodeBinary(t)
	home := t.TempDir()
	workspace := t.TempDir()
	sessionID := "ses_err01"
	dataDir, cutID, engine := newOpenCodeSourceFixture(t, workspace, sessionID)
	exportJSON, _ := json.Marshal(map[string]any{
		"data": map[string]any{
			"info":     map[string]any{"id": sessionID, "location": map[string]any{"directory": filepath.ToSlash(workspace)}},
			"messages": []map[string]any{{"id": "m1", "type": "user", "text": "请实现摘要"}},
		},
	})
	task := handoffengine.Task{Handoff: handoff.Record{
		ID: "ho-opencode-src", Status: handoff.StatusSummarizing, Attempt: 1,
		SourceAgent: opencode.Agent, SourceCWD: workspace, CutID: cutID,
		TargetAgent: "claude", TargetCwd: workspace,
	}}

	t.Run("timeout", func(t *testing.T) {
		env := []string{"FAKE_OPENCODE_EXPORT=" + string(exportJSON), "FAKE_OPENCODE_MODE=sleep"}
		src := handoffadapter.NewOpenCodeSource(
			handoffadapter.SourceConfig{
				DeviceConfig: handoffadapter.DeviceConfig{
					DataDir: dataDir, Display: "OpenCode",
					Token: func() (string, bool) { return "ard_test", true }, Environ: func() []string { return env },
					Timeout: 300 * time.Millisecond,
				},
				Engine: engine, Upload: &recordingUploader{},
			},
			handoffadapter.OpenCodeConfig{Bin: bin, Home: home, Environ: func() []string { return env }, Timeout: 300 * time.Millisecond},
		)
		if _, err := src.Summarize(context.Background(), task); !errors.Is(err, handoffengine.ErrSummarizeTimeout) {
			t.Fatalf("err = %v, want ErrSummarizeTimeout", err)
		}
	})

	t.Run("output_limit", func(t *testing.T) {
		env := []string{"FAKE_OPENCODE_EXPORT=" + string(exportJSON), "FAKE_OPENCODE_MODE=oversize"}
		src := handoffadapter.NewOpenCodeSource(
			handoffadapter.SourceConfig{
				DeviceConfig: handoffadapter.DeviceConfig{
					DataDir: dataDir, Display: "OpenCode",
					Token: func() (string, bool) { return "ard_test", true }, Environ: func() []string { return env },
					MaxOutput: 512,
				},
				Engine: engine, Upload: &recordingUploader{},
			},
			handoffadapter.OpenCodeConfig{Bin: bin, Home: home, Environ: func() []string { return env }, MaxOutput: 512},
		)
		if _, err := src.Summarize(context.Background(), task); !errors.Is(err, handoffengine.ErrSummarizeOutputLimit) {
			t.Fatalf("err = %v, want ErrSummarizeOutputLimit", err)
		}
	})
}

func TestOpenCodeTargetCreatesWithPreassignedIDAndReadsRedactedHistory(t *testing.T) {
	bin := buildFakeOpenCodeBinary(t)
	home := t.TempDir()
	workspace := t.TempDir()
	stateDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "target-invocations.jsonl")

	record := targetRecord()
	record.TargetAgent = opencode.Agent
	record.TargetCwd = workspace
	bodyWithSecret := targetBody + "\nAPI_KEY=supersecretvalue123\n"
	message := handoff.InjectionMessage(record, bodyWithSecret)

	t.Run("idle_succeeded", func(t *testing.T) {
		_ = os.Remove(logPath)
		env := []string{
			"FAKE_OPENCODE_LOG=" + logPath,
			"FAKE_OPENCODE_STATE_DIR=" + stateDir,
		}
		target := handoffadapter.NewOpenCodeTarget(
			handoffadapter.TargetConfig{
				DeviceConfig: handoffadapter.DeviceConfig{
					DataDir: t.TempDir(), Display: "OpenCode",
					Token: func() (string, bool) { return "ard_test", true }, Environ: func() []string { return env },
				},
				Download: func(context.Context, string, string) (handoff.SummaryContent, error) {
					return handoff.SummaryContent{Body: bodyWithSecret}, nil
				},
			},
			handoffadapter.OpenCodeConfig{Bin: bin, Home: home, Environ: func() []string { return env }},
		)

		creation, err := target.CreateTarget(context.Background(), targetTask(record))
		if err != nil {
			t.Fatalf("CreateTarget failed: %v", err)
		}
		if !opencode.ValidSessionID(creation.ThreadID) || !strings.HasPrefix(creation.ThreadID, "ses_") {
			t.Fatalf("invalid pre-assigned session ID: %q", creation.ThreadID)
		}
		if !creation.FirstTurnCompleted || creation.TurnStatus != "completed" || !creation.Recovered {
			t.Fatalf("unexpected creation turn state: %+v", creation)
		}
		if !creation.Head.Valid() || len(creation.Lines) == 0 {
			t.Fatalf("invalid head or empty lines: %+v", creation)
		}
		first, ok := handoff.FirstUserMessage(creation.Lines)
		if !ok || first != redact.Text(message) {
			t.Fatalf("first user message mismatch: ok=%v", ok)
		}
		if strings.Contains(strings.Join(creation.Lines, "\n"), "supersecretvalue123") {
			t.Fatal("secret leaked into redacted Lines")
		}
		report := handoff.TargetReport{
			Role:               handoff.RoleTarget,
			Passed:             true,
			TargetIdentity:     creation.TargetIdentity,
			InjectedMessage:    creation.InjectedMessage,
			Lines:              creation.Lines,
			Head:               creation.Head,
			FirstTurnCompleted: creation.FirstTurnCompleted,
			TurnStatus:         creation.TurnStatus,
			Recovered:          creation.Recovered,
		}
		if err := report.Validate(); err != nil {
			t.Fatalf("TargetReport.Validate() failed: %v", err)
		}

		calls := readFakeInvocations(t, logPath)
		if len(calls) != 2 {
			t.Fatalf("calls = %d, want 2 (run, export): %+v", len(calls), calls)
		}
		if !slices.Contains(calls[0].Args, "--session") || !slices.Contains(calls[0].Args, creation.ThreadID) {
			t.Fatalf("run did not pass pre-assigned session id: %v", calls[0].Args)
		}
		// The binding must report the same file identity the Runner computes when
		// it scans the derived transcript; otherwise the Hub would create a
		// second copy for the same session.
		if creation.TargetIdentity.NativePath == "" {
			t.Fatal("target identity has no native path")
		}
		wantInstance, idErr := fileidentity.ID(creation.TargetIdentity.NativePath)
		if idErr != nil {
			t.Fatalf("fileidentity.ID(%q): %v", creation.TargetIdentity.NativePath, idErr)
		}
		if creation.TargetIdentity.FileInstanceID != wantInstance {
			t.Fatalf("FileInstanceID = %q, want derived file identity %q", creation.TargetIdentity.FileInstanceID, wantInstance)
		}
		if !strings.Contains(creation.TargetIdentity.NativePath, filepath.Join("derived", "opencode")) {
			t.Fatalf("NativePath = %q, want a derived transcript path", creation.TargetIdentity.NativePath)
		}
	})

	t.Run("assistant_text_without_idle", func(t *testing.T) {
		env := []string{
			"FAKE_OPENCODE_STATE_DIR=" + stateDir,
			`FAKE_OPENCODE_STREAM={"type":"text","sessionID":"__SESSION__","part":{"type":"text","text":"已收到"}}` + "\n",
		}
		target := handoffadapter.NewOpenCodeTarget(
			handoffadapter.TargetConfig{
				DeviceConfig: handoffadapter.DeviceConfig{
					DataDir: t.TempDir(), Display: "OpenCode",
					Token: func() (string, bool) { return "ard_test", true }, Environ: func() []string { return env },
				},
				Download: func(context.Context, string, string) (handoff.SummaryContent, error) {
					return handoff.SummaryContent{Body: targetBody}, nil
				},
			},
			handoffadapter.OpenCodeConfig{Bin: bin, Home: home, Environ: func() []string { return env }},
		)
		creation, err := target.CreateTarget(context.Background(), targetTask(record))
		if err != nil {
			t.Fatalf("CreateTarget failed: %v", err)
		}
		if !creation.FirstTurnCompleted || creation.TurnStatus != "completed" {
			t.Fatalf("expected completed from assistant text, got %+v", creation)
		}
	})

	t.Run("failed_turn_records_id_and_retries_without_recreating", func(t *testing.T) {
		_ = os.Remove(logPath)
		dataDir := t.TempDir()
		failMode := true
		envFn := func() []string {
			if failMode {
				return []string{
					"FAKE_OPENCODE_LOG=" + logPath,
					"FAKE_OPENCODE_STATE_DIR=" + stateDir,
					"FAKE_OPENCODE_MODE=fail_turn",
				}
			}
			return []string{
				"FAKE_OPENCODE_LOG=" + logPath,
				"FAKE_OPENCODE_STATE_DIR=" + stateDir,
			}
		}
		target := handoffadapter.NewOpenCodeTarget(
			handoffadapter.TargetConfig{
				DeviceConfig: handoffadapter.DeviceConfig{
					DataDir: dataDir, Display: "OpenCode",
					Token: func() (string, bool) { return "ard_test", true }, Environ: envFn,
				},
				Download: func(context.Context, string, string) (handoff.SummaryContent, error) {
					return handoff.SummaryContent{Body: targetBody}, nil
				},
			},
			handoffadapter.OpenCodeConfig{Bin: bin, Home: home, Environ: envFn},
		)

		// First attempt fails (session not saved yet, but ThreadID was pre-assigned
		// and printed in the stream).
		_, err := target.CreateTarget(context.Background(), targetTask(record))
		var createErr *handoffengine.TargetCreateError
		if !errors.As(err, &createErr) || !opencode.ValidSessionID(createErr.ThreadID) {
			t.Fatalf("expected TargetCreateError with pre-assigned ThreadID, got %v", err)
		}

		// Receipt must already record the ThreadID even though NativePath was empty.
		receipt, found, loadErr := (handoffadapter.ReceiptStore{DataDir: dataDir}).Load(record)
		if loadErr != nil || !found || receipt.ThreadID != createErr.ThreadID {
			t.Fatalf("receipt = (%+v, %v, %v), want ThreadID %q", receipt, found, loadErr, createErr.ThreadID)
		}

		// Simulate the session actually having been persisted before failure, then
		// retry CreateTarget: it must call ReadSession on the recorded ID and NEVER
		// invoke `opencode run` a second time.
		failMode = false
		msg := handoff.InjectionMessage(record, targetBody)
		savedEnv, _ := json.Marshal(map[string]any{
			"data": map[string]any{
				"info": map[string]any{
					"id":       receipt.ThreadID,
					"location": map[string]any{"directory": filepath.ToSlash(workspace)},
				},
				"messages": []map[string]any{
					{"id": "m1", "type": "user", "text": msg},
				},
			},
		})
		if err := os.WriteFile(filepath.Join(stateDir, receipt.ThreadID+".json"), savedEnv, 0o600); err != nil {
			t.Fatal(err)
		}

		creation, err := target.CreateTarget(context.Background(), targetTask(record))
		if err != nil {
			t.Fatalf("retry CreateTarget failed: %v", err)
		}
		if creation.ThreadID != receipt.ThreadID {
			t.Fatalf("retry ThreadID = %q, want %q", creation.ThreadID, receipt.ThreadID)
		}

		calls := readFakeInvocations(t, logPath)
		runCalls := 0
		for _, c := range calls {
			if len(c.Args) > 0 && c.Args[0] == "run" {
				runCalls++
			}
		}
		if runCalls != 1 {
			t.Fatalf("opencode run called %d times, want 1 (idempotent retry)", runCalls)
		}
	})
}

type fakeHandoffRepo struct{}

func (fakeHandoffRepo) CreateHandoff(context.Context, handoff.Record) error {
	return nil
}
func (fakeHandoffRepo) CreateHandoffWithEvent(context.Context, handoff.Record, handoff.Event) error {
	return nil
}
func (fakeHandoffRepo) Handoff(context.Context, string) (handoff.Record, error) {
	return handoff.Record{}, handoff.ErrNotFound
}
func (fakeHandoffRepo) HandoffsBySource(context.Context, string) ([]handoff.Record, error) {
	return nil, nil
}
func (fakeHandoffRepo) HandoffByRequest(context.Context, string) (handoff.Record, bool, error) {
	return handoff.Record{}, false, nil
}
func (fakeHandoffRepo) ActiveHandoff(context.Context, string) (handoff.Record, bool, error) {
	return handoff.Record{}, false, nil
}
func (fakeHandoffRepo) UpdateHandoff(context.Context, handoff.Record) error {
	return nil
}
func (fakeHandoffRepo) UpdateHandoffWithEvent(context.Context, handoff.Record, handoff.Status, handoff.Event) error {
	return nil
}

type fakeHandoffSources struct {
	byLineage map[string]handoff.Source
}

func (f fakeHandoffSources) HandoffSource(_ context.Context, _ handoff.Caller, id string) (handoff.Source, error) {
	info, ok := f.byLineage[id]
	if !ok {
		return handoff.Source{}, handoff.ErrSourceNotBound
	}
	return info, nil
}

func TestOpenCodeRegistryAndHubDispatch(t *testing.T) {
	bin := buildFakeOpenCodeBinary(t)
	home := t.TempDir()
	env := []string{
		"FAKE_OPENCODE_VERSION=2.3.0",
		`FAKE_OPENCODE_AUTH=[{"id":"openai","connections":[{"type":"credential"}]}]`,
	}
	src := handoffadapter.NewOpenCodeSource(
		handoffadapter.SourceConfig{DeviceConfig: handoffadapter.DeviceConfig{DataDir: t.TempDir(), Display: "OpenCode"}},
		handoffadapter.OpenCodeConfig{Bin: bin, Home: home, Environ: func() []string { return env }},
	)
	tgt := handoffadapter.NewOpenCodeTarget(
		handoffadapter.TargetConfig{DeviceConfig: handoffadapter.DeviceConfig{DataDir: t.TempDir(), Display: "OpenCode"}},
		handoffadapter.OpenCodeConfig{Bin: bin, Home: home, Environ: func() []string { return env }},
	)

	registry := handoffadapter.NewRegistry(
		[]handoffadapter.SourceRole{src, nil},
		[]handoffadapter.TargetRole{tgt, nil},
		[]handoffadapter.AgentInfo{
			{Name: opencode.Agent, Display: "OpenCode"},
			{Name: "claude", Display: "Claude"},
		},
	)
	if !registry.Supported(opencode.Agent) || registry.Display(opencode.Agent) != "OpenCode" {
		t.Fatal("opencode missing from registry")
	}
	if outcome := registry.ProbeSource(context.Background(), handoffengine.Task{Handoff: handoff.Record{SourceAgent: opencode.Agent}}); !outcome.Passed {
		t.Fatalf("ProbeSource(opencode) = %+v", outcome)
	}
	if outcome := registry.ProbeTarget(context.Background(), handoffengine.Task{Handoff: handoff.Record{TargetAgent: opencode.Agent}}); !outcome.Passed {
		t.Fatalf("ProbeTarget(opencode) = %+v", outcome)
	}

	// Verify Hub service accepts OpenCode as both source and target when
	// present in the registry, while still excluding an un-registered Agent.
	hubSvc := handoffhub.New(
		fakeHandoffRepo{},
		fakeHandoffSources{byLineage: map[string]handoff.Source{
			"lin-claude":   {LineageID: "lin-claude", Agent: "claude", DeviceID: "dev-a", CWD: "/repo"},
			"lin-opencode": {LineageID: "lin-opencode", Agent: opencode.Agent, DeviceID: "dev-a", CWD: "/repo"},
			"lin-missing":  {LineageID: "lin-missing", Agent: "nilagent", DeviceID: "dev-a", CWD: "/repo"},
		}},
		handoffhub.Options{Agents: registry},
	)
	admin := handoff.Caller{Principal: "admin", Admin: true}
	if _, err := hubSvc.Create(context.Background(), admin, handoff.CreateRequest{
		SourceLineageID: "lin-claude", TargetAgent: opencode.Agent, TargetDeviceID: "dev-b", TargetCwd: "/repo",
	}); err != nil {
		t.Fatalf("Hub Create claude -> opencode failed: %v", err)
	}
	if _, err := hubSvc.Create(context.Background(), admin, handoff.CreateRequest{
		SourceLineageID: "lin-opencode", TargetAgent: "claude", TargetDeviceID: "dev-b", TargetCwd: "/repo",
	}); err != nil {
		t.Fatalf("Hub Create opencode -> claude failed: %v", err)
	}
	if _, err := hubSvc.Create(context.Background(), admin, handoff.CreateRequest{
		SourceLineageID: "lin-claude", TargetAgent: "nilagent", TargetDeviceID: "dev-b", TargetCwd: "/repo",
	}); !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("Hub Create -> nilagent err = %v, want ErrInvalidRequest", err)
	}
	if _, err := hubSvc.Create(context.Background(), admin, handoff.CreateRequest{
		SourceLineageID: "lin-missing", TargetAgent: "claude", TargetDeviceID: "dev-b", TargetCwd: "/repo",
	}); !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("Hub Create nilagent -> claude err = %v, want ErrInvalidRequest", err)
	}
}
