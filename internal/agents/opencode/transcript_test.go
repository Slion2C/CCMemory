package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	sessions "agentrepo/internal/sessions"
)

type fakeRunner struct {
	mu      sync.Mutex
	calls   []string
	handler func(ctx context.Context, home, method, path string) ([]byte, error)
}

func (f *fakeRunner) API(ctx context.Context, home, method, path string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, method+" "+path)
	f.mu.Unlock()
	if method != "GET" {
		return nil, fmt.Errorf("unexpected non-GET %s", method)
	}
	return f.handler(ctx, home, method, path)
}

func (f *fakeRunner) resetCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.calls...)
	f.calls = nil
	return out
}

func mustReadFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

func TestDecodeMapping(t *testing.T) {
	tr := Transcript{}

	t.Run("meta_line", func(t *testing.T) {
		msgs, warns := tr.Decode([]byte(`{"kind":"meta","id":"ses_1","directory":"/repo"}`))
		if len(msgs) != 0 || len(warns) != 0 {
			t.Fatalf("got msgs=%+v warns=%+v, want empty", msgs, warns)
		}
	})

	t.Run("user", func(t *testing.T) {
		msgs, warns := tr.Decode([]byte(`{"kind":"message","message":{"id":"m1","type":"user","time":{"created":1700000001000},"text":"Hello OpenCode"}}`))
		if len(warns) != 0 || len(msgs) != 1 {
			t.Fatalf("got msgs=%+v warns=%+v", msgs, warns)
		}
		if msgs[0].Role != "user" || msgs[0].Text != "Hello OpenCode" || msgs[0].Time != "2023-11-14T22:13:21Z" {
			t.Fatalf("unexpected msg: %+v", msgs[0])
		}
	})

	t.Run("assistant_text_reasoning_completed_and_error_tools", func(t *testing.T) {
		line := `{"kind":"message","message":{"id":"m2","type":"assistant","time":{"created":1700000002000,"completed":1700000003000},"content":[{"type":"reasoning","text":"secret"},{"type":"text","text":"Running"},{"type":"tool","id":"c1","name":"bash","state":{"status":"completed","input":{"command":"ls"},"content":[{"type":"text","text":"ok"}]}},{"type":"tool","id":"c2","name":"bash","state":{"status":"error","input":{"command":"bad"},"error":{"type":"err","message":"boom"}}}]}}`
		msgs, warns := tr.Decode([]byte(line))
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings: %+v", warns)
		}
		if len(msgs) != 5 {
			t.Fatalf("got %d messages, want 5: %+v", len(msgs), msgs)
		}
		if msgs[0].Role != "assistant" || msgs[0].Text != "Running" {
			t.Fatalf("msg[0] = %+v", msgs[0])
		}
		if msgs[1].Meta == nil || msgs[1].Meta.Kind != sessions.BlockToolCall || msgs[1].Meta.CallID != "c1" {
			t.Fatalf("msg[1] = %+v", msgs[1])
		}
		if msgs[2].Meta == nil || msgs[2].Meta.Kind != sessions.BlockToolResult || msgs[2].Meta.IsError || msgs[2].Text != "ok" {
			t.Fatalf("msg[2] = %+v", msgs[2])
		}
		if msgs[3].Meta == nil || msgs[3].Meta.Kind != sessions.BlockToolCall || msgs[3].Meta.CallID != "c2" {
			t.Fatalf("msg[3] = %+v", msgs[3])
		}
		if msgs[4].Meta == nil || msgs[4].Meta.Kind != sessions.BlockToolResult || !msgs[4].Meta.IsError || msgs[4].Text != "boom" {
			t.Fatalf("msg[4] = %+v", msgs[4])
		}
		for i, m := range msgs {
			if m.Time != "2023-11-14T22:13:22Z" {
				t.Fatalf("msg[%d].Time = %q, want RFC3339", i, m.Time)
			}
		}
	})

	t.Run("compaction", func(t *testing.T) {
		msgs, warns := tr.Decode([]byte(`{"kind":"message","message":{"id":"m3","type":"compaction","time":{"created":1700000003500},"status":"completed"}}`))
		if len(warns) != 0 || len(msgs) != 1 || msgs[0].Meta == nil || msgs[0].Meta.Kind != sessions.BlockSystemNotice || msgs[0].Text != "对话已压缩" {
			t.Fatalf("got msgs=%+v warns=%+v", msgs, warns)
		}
	})

	t.Run("shell_exited_and_running", func(t *testing.T) {
		exited := `{"kind":"message","message":{"id":"m4","type":"shell","shellID":"sh1","command":"pwd","status":"exited","exit":0,"output":{"output":"/repo"},"time":{"created":1700000004000}}}`
		msgs, warns := tr.Decode([]byte(exited))
		if len(warns) != 0 || len(msgs) != 2 {
			t.Fatalf("exited got msgs=%+v warns=%+v", msgs, warns)
		}
		if msgs[0].Meta.Kind != sessions.BlockToolCall || msgs[0].Meta.ToolName != "shell" || msgs[1].Meta.Kind != sessions.BlockToolResult || msgs[1].Meta.IsError || msgs[1].Text != "/repo" {
			t.Fatalf("shell exited decoded unexpectedly: %+v", msgs)
		}

		running := `{"kind":"message","message":{"id":"m5","type":"shell","shellID":"sh2","command":"sleep 5","status":"running","time":{"created":1700000004000}}}`
		msgs, warns = tr.Decode([]byte(running))
		if len(warns) != 0 || len(msgs) != 1 || msgs[0].Meta.Kind != sessions.BlockToolCall {
			t.Fatalf("shell running got msgs=%+v warns=%+v", msgs, warns)
		}
	})

	t.Run("system_synthetic_skill", func(t *testing.T) {
		for _, typ := range []string{"system", "synthetic", "skill"} {
			line := fmt.Sprintf(`{"kind":"message","message":{"id":"m6","type":%q,"text":"notice text","time":{"created":1700000004000}}}`, typ)
			msgs, warns := tr.Decode([]byte(line))
			if len(warns) != 0 || len(msgs) != 1 || msgs[0].Meta == nil || msgs[0].Meta.Kind != sessions.BlockSystemNotice || msgs[0].Text != "notice text" {
				t.Fatalf("%s with text got msgs=%+v warns=%+v", typ, msgs, warns)
			}
			emptyLine := fmt.Sprintf(`{"kind":"message","message":{"id":"m7","type":%q,"text":"  ","time":{"created":1700000004000}}}`, typ)
			msgs, warns = tr.Decode([]byte(emptyLine))
			if len(warns) != 0 || len(msgs) != 0 {
				t.Fatalf("%s empty text got msgs=%+v warns=%+v", typ, msgs, warns)
			}
		}
	})

	t.Run("silent_control_types", func(t *testing.T) {
		for _, typ := range []string{"idle", "agent-switched", "model-switched", "location-switched"} {
			line := fmt.Sprintf(`{"kind":"message","message":{"id":"m8","type":%q,"time":{"created":1700000004000}}}`, typ)
			msgs, warns := tr.Decode([]byte(line))
			if len(msgs) != 0 || len(warns) != 0 {
				t.Fatalf("%s got msgs=%+v warns=%+v, want empty", typ, msgs, warns)
			}
		}
	})

	t.Run("unknown_corrupt_truncated", func(t *testing.T) {
		msgs, warns := tr.Decode([]byte(`{"kind":"message","message":{"id":"m9","type":"future-event"}}`))
		if len(msgs) != 0 || len(warns) != 1 || warns[0].Kind != sessions.Unsupported {
			t.Fatalf("unknown got msgs=%+v warns=%+v", msgs, warns)
		}
		_, warns = tr.Decode([]byte(`{"kind":"message",`))
		if len(warns) != 1 || warns[0].Kind != sessions.Truncated {
			t.Fatalf("truncated warns = %+v", warns)
		}
		_, warns = tr.Decode([]byte(`{"kind":123}`))
		if len(warns) != 1 || warns[0].Kind != sessions.Corrupt {
			t.Fatalf("corrupt warns = %+v", warns)
		}
	})
}

func TestInspectMatchValidIDResumeTurnState(t *testing.T) {
	tr := Transcript{}

	// Match
	for _, tc := range []struct {
		rel  string
		want bool
	}{
		{"ses_123.jsonl", true},
		{"sesABC.jsonl", true},
		{".index.json", false},
		{"nested/ses_123.jsonl", false},
		{"other_123.jsonl", false},
		{"ses_123.txt", false},
	} {
		if got := tr.Match(tc.rel); got != tc.want {
			t.Errorf("Match(%q) = %v, want %v", tc.rel, got, tc.want)
		}
	}

	// ValidSessionID
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"ses_0123456789abcdef", true},
		{"ses1", true},
		{"", false},
		{"11111111-1111-4111-8111-111111111111", false},
		{"../ses_1", false},
		{"ses_" + strings.Repeat("a", 130), false},
	} {
		if got := ValidSessionID(tc.id); got != tc.want {
			t.Errorf("ValidSessionID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}

	// ResumeArgs
	if got := tr.ResumeArgs(""); len(got) != 0 {
		t.Fatalf("ResumeArgs empty = %v", got)
	}
	if got := tr.ResumeArgs("ses_abc"); !slices.Equal(got, []string{"--session", "ses_abc"}) {
		t.Fatalf("ResumeArgs = %v", got)
	}

	// Inspect main with heuristic title fallback
	dir := t.TempDir()
	path := filepath.Join(dir, "ses_main.jsonl")
	content := strings.Join([]string{
		`{"kind":"meta","id":"ses_main","directory":"/repo/a"}`,
		`{"kind":"message","message":{"id":"m1","type":"user","text":"   Implement OpenCode   adapter  ","time":{"created":1700000000000}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	info, warns, err := tr.Inspect(path, int64(len(content)))
	if err != nil || len(warns) != 0 {
		t.Fatalf("Inspect err=%v warns=%+v", err, warns)
	}
	if info.ID != "ses_main" || info.CWD != "/repo/a" || info.Title != "Implement OpenCode adapter" || info.Excluded {
		t.Fatalf("Inspect info = %+v", info)
	}

	// Inspect sub-agent excluded
	subPath := filepath.Join(dir, "ses_sub.jsonl")
	subContent := `{"kind":"meta","id":"ses_sub","directory":"/repo/a","parentID":"ses_main"}` + "\n"
	if err := os.WriteFile(subPath, []byte(subContent), 0o600); err != nil {
		t.Fatal(err)
	}
	subInfo, _, err := tr.Inspect(subPath, int64(len(subContent)))
	if err != nil || !subInfo.Excluded {
		t.Fatalf("sub Inspect = %+v, %v", subInfo, err)
	}

	// Inspect missing ID
	noIDPath := filepath.Join(dir, "ses_missing.jsonl")
	noIDContent := `{"kind":"meta","directory":"/repo/a"}` + "\n"
	if err := os.WriteFile(noIDPath, []byte(noIDContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tr.Inspect(noIDPath, int64(len(noIDContent))); !errors.Is(err, sessions.ErrMissingSessionID) {
		t.Fatalf("missing id Inspect err = %v, want ErrMissingSessionID", err)
	}

	// TurnEnded & DeriveTurnState
	if !TurnEnded([]byte(`{"kind":"message","message":{"type":"idle","outcome":"succeeded"}}`)) {
		t.Fatal("TurnEnded(idle) = false")
	}
	if TurnEnded([]byte(`{"kind":"message","message":{"type":"assistant"}}`)) {
		t.Fatal("TurnEnded(assistant) = true")
	}
	if got := tr.DeriveTurnState([]byte(`{"kind":"message","message":{"type":"user"}}` + "\n")); got != sessions.TurnThinking {
		t.Fatalf("DeriveTurnState(user) = %v", got)
	}
	if got := tr.DeriveTurnState([]byte(`{"kind":"message","message":{"type":"assistant","content":[{"type":"tool","state":{"status":"running"}}]}}`)); got != sessions.TurnRunningTool {
		t.Fatalf("DeriveTurnState(running tool) = %v", got)
	}
	if got := tr.DeriveTurnState([]byte(`{"kind":"message","message":{"type":"idle"}}`)); got != sessions.TurnIdle {
		t.Fatalf("DeriveTurnState(idle) = %v", got)
	}
}

func TestMaterializeLifecycleAndSession(t *testing.T) {
	mainRaw := mustReadFixture(t, "main_session.json")
	streamRaw := mustReadFixture(t, "streaming_session.json")

	type fixtureEnv struct {
		Data ExportData `json:"data"`
	}
	var mainEnv, streamEnv fixtureEnv
	if err := json.Unmarshal(mainRaw, &mainEnv); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(streamRaw, &streamEnv); err != nil {
		t.Fatal(err)
	}

	currentList := []SessionInfo{mainEnv.Data.Info, streamEnv.Data.Info}
	exports := map[string][]byte{
		"ses_main001":   mainRaw,
		"ses_stream001": streamRaw,
	}
	var listErr error
	var failID string
	var notFoundID string

	runner := &fakeRunner{
		handler: func(_ context.Context, _ string, _ string, path string) ([]byte, error) {
			if strings.HasPrefix(path, "/api/session?") {
				if listErr != nil {
					return nil, listErr
				}
				return json.Marshal(struct {
					Data []SessionInfo `json:"data"`
				}{Data: currentList})
			}
			for id, raw := range exports {
				if path == "/api/experimental/session/"+id+"/export" {
					if failID == id {
						return nil, errors.New("temporary export error")
					}
					if notFoundID == id {
						return nil, errors.New("OpenCode CLI 执行失败：exit status 1：HTTP 404 Not Found")
					}
					return raw, nil
				}
			}
			return nil, fmt.Errorf("unexpected path %s", path)
		},
	}

	tr := Transcript{Runner: runner}
	ctx := context.Background()
	home := t.TempDir()
	derivedDir := t.TempDir()

	// 1. Initial build
	warns, err := tr.Materialize(ctx, home, derivedDir)
	if err != nil || len(warns) != 0 {
		t.Fatalf("initial Materialize warns=%+v err=%v", warns, err)
	}
	mainPath := filepath.Join(derivedDir, "ses_main001.jsonl")
	streamPath := filepath.Join(derivedDir, "ses_stream001.jsonl")
	mainStat1, err := os.Stat(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	streamBytes, err := os.ReadFile(streamPath)
	if err != nil {
		t.Fatal(err)
	}
	// Streaming assistant message must be excluded: only meta + 1 user message = 2 lines.
	if gotLines := strings.Count(string(streamBytes), "\n"); gotLines != 2 {
		t.Fatalf("streaming lines = %d, want 2 (streaming message excluded):\n%s", gotLines, streamBytes)
	}

	// 2. Unchanged time.updated -> no export calls
	runner.resetCalls()
	warns, err = tr.Materialize(ctx, home, derivedDir)
	if err != nil || len(warns) != 0 {
		t.Fatalf("unchanged Materialize warns=%+v err=%v", warns, err)
	}
	calls := runner.resetCalls()
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "GET /api/session?") {
		t.Fatalf("expected only list call when updated unchanged, got %v", calls)
	}

	// 3. New message on main session -> grows in place (os.SameFile == true)
	var updatedMain fixtureEnv
	_ = json.Unmarshal(mainRaw, &updatedMain)
	updatedMain.Data.Info.Time.Updated = 1700000009000
	updatedMain.Data.Messages = append(updatedMain.Data.Messages, json.RawMessage(`{"id":"msg_5","type":"user","time":{"created":1700000008000},"text":"Follow-up"}`))
	exports["ses_main001"], _ = json.Marshal(updatedMain)
	currentList[0] = updatedMain.Data.Info

	warns, err = tr.Materialize(ctx, home, derivedDir)
	if err != nil || len(warns) != 0 {
		t.Fatalf("append Materialize warns=%+v err=%v", warns, err)
	}
	mainStat2, err := os.Stat(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(mainStat1, mainStat2) {
		t.Fatal("expected appended file to keep same inode/file identity")
	}
	if mainStat2.Size() <= mainStat1.Size() {
		t.Fatalf("expected file size to grow (%d -> %d)", mainStat1.Size(), mainStat2.Size())
	}

	// 4. Streaming message completes -> now included in derived file
	var completedStream fixtureEnv
	_ = json.Unmarshal(streamRaw, &completedStream)
	completedStream.Data.Info.Time.Updated = 1700000015000
	completedStream.Data.Messages[1] = json.RawMessage(`{"id":"msg_11","type":"assistant","time":{"created":1700000010200,"completed":1700000014000},"content":[{"type":"text","text":"Completed output"}]}`)
	exports["ses_stream001"], _ = json.Marshal(completedStream)
	currentList[1] = completedStream.Data.Info
	if warns, err = tr.Materialize(ctx, home, derivedDir); err != nil || len(warns) != 0 {
		t.Fatalf("completed stream Materialize warns=%+v err=%v", warns, err)
	}
	streamBytes, _ = os.ReadFile(streamPath)
	if gotLines := strings.Count(string(streamBytes), "\n"); gotLines != 3 {
		t.Fatalf("completed stream lines = %d, want 3", gotLines)
	}

	// 5. Revert (message removed) -> file rewritten
	updatedMain.Data.Info.Time.Updated = 1700000020000
	updatedMain.Data.Messages = updatedMain.Data.Messages[:2]
	exports["ses_main001"], _ = json.Marshal(updatedMain)
	currentList[0] = updatedMain.Data.Info
	if warns, err = tr.Materialize(ctx, home, derivedDir); err != nil || len(warns) != 0 {
		t.Fatalf("revert Materialize warns=%+v err=%v", warns, err)
	}
	revertedBytes, _ := os.ReadFile(mainPath)
	if gotLines := strings.Count(string(revertedBytes), "\n"); gotLines != 3 {
		t.Fatalf("reverted lines = %d, want 3:\n%s", gotLines, revertedBytes)
	}

	// 6. Export failure -> warning and previous derived file preserved
	beforeFailBytes, _ := os.ReadFile(mainPath)
	updatedMain.Data.Info.Time.Updated = 1700000025000
	currentList[0] = updatedMain.Data.Info
	failID = "ses_main001"
	warns, err = tr.Materialize(ctx, home, derivedDir)
	failID = ""
	if err != nil || len(warns) != 1 {
		t.Fatalf("expected 1 warning on export failure, got warns=%+v err=%v", warns, err)
	}
	afterFailBytes, _ := os.ReadFile(mainPath)
	if string(beforeFailBytes) != string(afterFailBytes) {
		t.Fatal("previous derived file mutated on export failure")
	}

	// 7. Removed from list -> derived file deleted
	currentList = []SessionInfo{completedStream.Data.Info}
	if warns, err = tr.Materialize(ctx, home, derivedDir); err != nil || len(warns) != 0 {
		t.Fatalf("prune Materialize warns=%+v err=%v", warns, err)
	}
	if _, err := os.Stat(mainPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale derived file still exists: err=%v", err)
	}

	// 8. List failure -> returns error
	listErr = errors.New("list failed")
	if _, err := tr.Materialize(ctx, home, derivedDir); err == nil {
		t.Fatal("expected list error")
	}
	listErr = nil

	// 9. MaterializeSession + 404 handling
	if _, err := tr.MaterializeSession(ctx, home, derivedDir, "../bad"); err == nil {
		t.Fatal("expected invalid session id error")
	}
	notFoundID = "ses_stream001"
	if warns, err := tr.MaterializeSession(ctx, home, derivedDir, "ses_stream001"); err != nil || len(warns) != 0 {
		t.Fatalf("expected 404 with existing derived file to succeed, got warns=%+v err=%v", warns, err)
	}
	exports["ses_missing01"] = nil
	notFoundID = "ses_missing01"
	if _, err := tr.MaterializeSession(ctx, home, derivedDir, "ses_missing01"); err == nil {
		t.Fatal("expected 404 without existing derived file to return error")
	}
}

func TestListSessionsCursorPagination(t *testing.T) {
	pages := 0
	runner := &fakeRunner{
		handler: func(_ context.Context, _, _, path string) ([]byte, error) {
			pages++
			switch pages {
			case 1:
				if strings.Contains(path, "cursor=") {
					t.Fatalf("unexpected cursor on page 1: %s", path)
				}
				return []byte(`{"data":[{"id":"ses_p1","time":{"created":1,"updated":1},"location":{"directory":"/a"}}],"cursor":{"next":"cur 2"}}`), nil
			case 2:
				if !strings.Contains(path, "cursor=cur+2") && !strings.Contains(path, "cursor=cur%202") {
					t.Fatalf("missing escaped cursor on page 2: %s", path)
				}
				return []byte(`{"data":[{"id":"ses_p2","time":{"created":2,"updated":2},"location":{"directory":"/b"}}],"cursor":{"next":null}}`), nil
			default:
				return nil, fmt.Errorf("too many pages: %d", pages)
			}
		},
	}

	sessions, err := listSessions(context.Background(), runner, "/home")
	if err != nil {
		t.Fatalf("listSessions error: %v", err)
	}
	if len(sessions) != 2 || sessions[0].ID != "ses_p1" || sessions[1].ID != "ses_p2" {
		t.Fatalf("unexpected sessions: %+v", sessions)
	}
}

// A home with more sessions than one scan's export budget must still list every
// session from the list call alone, exporting newest first and gaining the rest
// on later scans without rewriting what it already has.
func TestMaterializeBoundsExportsPerScanAcrossScans(t *testing.T) {
	total := exportBudgetPerScan + 3
	list := make([]SessionInfo, 0, total)
	exports := map[string][]byte{}
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("ses_budget%02d", i)
		info := SessionInfo{
			ID:       id,
			Title:    fmt.Sprintf("Session %d", i),
			Time:     SessionTime{Created: float64(1700000000000 + i), Updated: float64(1700000000000 + i)},
			Location: LocationRef{Directory: "/repo"},
		}
		list = append(list, info)
		data, err := json.Marshal(map[string]any{"data": map[string]any{
			"info": info,
			"messages": []map[string]any{
				{"id": "m1", "type": "user", "time": map[string]any{"created": 1700000000000 + i}, "text": "hi"},
			},
		}})
		if err != nil {
			t.Fatal(err)
		}
		exports[id] = data
	}
	var exportCalls []string
	runner := &fakeRunner{handler: func(_ context.Context, _ string, _ string, path string) ([]byte, error) {
		if strings.HasPrefix(path, "/api/session?") {
			return json.Marshal(struct {
				Data []SessionInfo `json:"data"`
			}{Data: list})
		}
		for id, raw := range exports {
			if path == "/api/experimental/session/"+id+"/export" {
				exportCalls = append(exportCalls, id)
				return raw, nil
			}
		}
		return nil, fmt.Errorf("unexpected path %s", path)
	}}
	tr := Transcript{Runner: runner}
	ctx := context.Background()
	home := t.TempDir()
	dir := t.TempDir()
	oldest := fmt.Sprintf("ses_budget%02d", 0)

	if warns, err := tr.Materialize(ctx, home, dir); err != nil || len(warns) != 0 {
		t.Fatalf("first scan warns=%+v err=%v", warns, err)
	}
	if len(exportCalls) != exportBudgetPerScan {
		t.Fatalf("first scan exported %d sessions, want budget %d", len(exportCalls), exportBudgetPerScan)
	}
	if exportCalls[0] != fmt.Sprintf("ses_budget%02d", total-1) {
		t.Fatalf("first export = %s, want newest session", exportCalls[0])
	}
	for _, info := range list {
		path := filepath.Join(dir, info.ID+".jsonl")
		if st, err := os.Stat(path); err != nil || st.Size() == 0 {
			t.Fatalf("session %s not listed after first scan: %v", info.ID, err)
		}
	}
	oldestPath := filepath.Join(dir, oldest+".jsonl")
	before, err := os.Stat(oldestPath)
	if err != nil {
		t.Fatal(err)
	}
	if lines := countLines(oldestPath); lines != 1 {
		t.Fatalf("unexported session should be meta-only, got %d lines", lines)
	}

	exportCalls = nil
	if warns, err := tr.Materialize(ctx, home, dir); err != nil || len(warns) != 0 {
		t.Fatalf("second scan warns=%+v err=%v", warns, err)
	}
	if len(exportCalls) != total-exportBudgetPerScan {
		t.Fatalf("second scan exported %d, want remaining %d", len(exportCalls), total-exportBudgetPerScan)
	}
	// The meta-only file was appended in place, not replaced: live streams and
	// history keep one file identity while a session only grows.
	after, err := os.Stat(oldestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatalf("derived file identity changed when the export arrived")
	}
	if lines := countLines(oldestPath); lines != 2 {
		t.Fatalf("exported session should have meta + 1 message, got %d lines", lines)
	}

	exportCalls = nil
	if warns, err := tr.Materialize(ctx, home, dir); err != nil || len(warns) != 0 {
		t.Fatalf("third scan warns=%+v err=%v", warns, err)
	}
	if len(exportCalls) != 0 {
		t.Fatalf("third scan re-exported %v", exportCalls)
	}
}

func countLines(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), string(rune(10)))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A managed launch mints the new session identity before the CLI runs, so the
// ID must satisfy the CLI's accepted shape and never repeat.
func TestNewSessionIDShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 32; i++ {
		id, err := NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		if !ValidSessionID(id) || !strings.HasPrefix(id, "ses_") {
			t.Fatalf("id = %q, want a valid ses_ identifier", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	var adapter sessions.TranscriptAdapter = Transcript{}
	generator, ok := adapter.(sessions.NewSessionIDGenerator)
	if !ok {
		t.Fatal("opencode transcript does not offer a new-session ID")
	}
	if id, ok := generator.NewSessionID(); !ok || !ValidSessionID(id) {
		t.Fatalf("generator = %q, %v", id, ok)
	}
}

// A frozen checkpoint package must render the same record stream the adapter
// writes for discovery, so history uploaded from a checkpoint matches history
// readers and the package content.
func TestRenderPackageMatchesDerivedTranscript(t *testing.T) {
	payload := mustReadFixture(t, "main_session.json")
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		t.Fatal(err)
	}
	inner := envelope.Data
	lines, err := (Transcript{}).RenderPackage(inner)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) < 2 {
		t.Fatalf("rendered %d lines, want meta plus messages", len(lines))
	}
	var meta struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal(lines[0], &meta); err != nil || meta.Kind != "meta" || meta.ID == "" {
		t.Fatalf("first line = %s (%v)", lines[0], err)
	}
	for i, line := range lines[1:] {
		if _, warns := (Transcript{}).Decode(line); len(warns) > 0 {
			t.Fatalf("line %d produced warnings %v: %s", i+1, warns, line)
		}
	}
	dir := t.TempDir()
	path, err := sessions.RenderPackageFile(dir, Transcript{}, inner)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Count(string(raw), "\n"), len(lines); got != want {
		t.Fatalf("rendered file has %d lines, want %d", got, want)
	}
	if _, err := (Transcript{}).RenderPackage([]byte(`{}`)); err == nil {
		t.Fatal("payload without info.id accepted")
	}
}
