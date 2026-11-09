package appserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fake app-server is a test-binary helper process. Production and tests
// share the same client; the test only replaces the process launcher, so the
// JSON-RPC framing, stdio handling, startup, shutdown and history parsing all
// run through the real code.

func TestFakeAppServerHelper(t *testing.T) {
	if os.Getenv("AGENTREPO_FAKE_APP_SERVER") != "1" {
		t.Skip("fake app-server helper")
	}
	os.Exit(runFakeAppServer())
}

type fakeState struct {
	Threads  map[string]*fakeThread `json:"threads"`
	Requests []fakeRequest          `json:"requests"`
	NextID   int                    `json:"nextId"`
}

type fakeRequest struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type fakeThread struct {
	ID        string     `json:"id"`
	CWD       string     `json:"cwd"`
	Path      string     `json:"path"`
	Ephemeral bool       `json:"ephemeral"`
	Turns     []fakeTurn `json:"turns"`
}

type fakeTurn struct {
	ID     string     `json:"id"`
	Status string     `json:"status"`
	Items  []fakeItem `json:"items"`
	Error  any        `json:"error,omitempty"`
}

type fakeItem struct {
	Type    string        `json:"type"`
	ID      string        `json:"id"`
	Content []fakeContent `json:"content,omitempty"`
	Text    string        `json:"text,omitempty"`
}

type fakeContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type fakeRPCIn struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type fakeRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func runFakeAppServer() int {
	version := envOr("AGENTREPO_FAKE_VERSION", "0.166.0")
	if os.Getenv("AGENTREPO_FAKE_VERSION_MODE") == "1" {
		fmt.Printf("codex-cli %s\n", version)
		return 0
	}
	stateDir := os.Getenv("AGENTREPO_FAKE_STATE")
	mode := os.Getenv("AGENTREPO_FAKE_MODE")
	store := &fakeStore{dir: stateDir, state: loadFakeState(stateDir)}
	enc := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	for scanner.Scan() {
		var in fakeRPCIn
		if err := json.Unmarshal(scanner.Bytes(), &in); err != nil {
			continue
		}
		if in.Method == "" {
			continue
		}
		if len(in.ID) == 0 || string(in.ID) == "null" {
			// initialized is a notification and has no response.
			store.record(in.Method, in.Params)
			continue
		}
		store.record(in.Method, in.Params)
		if mode == "ignore-turns-list" && in.Method == "thread/turns/list" {
			continue
		}
		reply := store.handle(in.Method, in.Params, mode, version, enc)
		if reply.err != nil {
			_ = enc.Encode(map[string]any{"id": json.RawMessage(in.ID), "error": reply.err})
			continue
		}
		_ = enc.Encode(map[string]any{"id": json.RawMessage(in.ID), "result": reply.result})
		if reply.after != nil {
			reply.after()
		}
	}
	return 0
}

type fakeStore struct {
	dir   string
	state *fakeState
}

func loadFakeState(dir string) *fakeState {
	state := &fakeState{Threads: map[string]*fakeThread{}}
	if dir == "" {
		return state
	}
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		_ = json.Unmarshal(data, state)
	}
	if state.Threads == nil {
		state.Threads = map[string]*fakeThread{}
	}
	return state
}

func (s *fakeStore) save() {
	if s.dir == "" {
		return
	}
	data, err := json.Marshal(s.state)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(s.dir, "state.json"), data, 0o600)
}

func (s *fakeStore) record(method string, params json.RawMessage) {
	s.state.Requests = append(s.state.Requests, fakeRequest{Method: method, Params: params})
	s.save()
}

type fakeReply struct {
	result any
	err    *fakeRPCError
	after  func()
}

func (s *fakeStore) handle(method string, params json.RawMessage, mode, version string, enc *json.Encoder) fakeReply {
	if mode == "old-protocol" && method == "turn/start" {
		return fakeReply{err: unknownMethod(method)}
	}
	switch method {
	case "initialize":
		return fakeReply{result: map[string]any{
			"userAgent":      "fake/" + version + " (Windows test) (agentrepo; 0.0.0)",
			"platformFamily": "windows",
			"platformOs":     "windows",
		}}
	case "thread/start":
		result, err := s.threadStart(params, mode)
		return fakeReply{result: result, err: err}
	case "turn/start":
		return s.turnStart(params, mode, enc)
	case "thread/resume":
		result, err := s.threadResume(params)
		return fakeReply{result: result, err: err}
	case "thread/turns/list":
		result, err := s.turnsList(params)
		return fakeReply{result: result, err: err}
	case "thread/read":
		result, err := s.threadResume(params)
		return fakeReply{result: result, err: err}
	default:
		return fakeReply{err: unknownMethod(method)}
	}
}

func unknownMethod(method string) *fakeRPCError {
	return &fakeRPCError{Code: -32600, Message: "Invalid request: unknown variant `" + method + "`, expected one of `initialize`, `thread/start`, `turn/start`, `thread/resume`, `thread/turns/list`"}
}

func invalidParams(message string) *fakeRPCError {
	return &fakeRPCError{Code: -32602, Message: message}
}

func (s *fakeStore) threadStart(params json.RawMessage, mode string) (any, *fakeRPCError) {
	var p struct {
		CWD            string          `json:"cwd"`
		Ephemeral      bool            `json:"ephemeral"`
		ApprovalPolicy json.RawMessage `json:"approvalPolicy"`
		Sandbox        string          `json:"sandbox"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, invalidParams("thread/start 参数无效")
	}
	if p.CWD == "" {
		return nil, invalidParams("thread/start 缺少 cwd")
	}
	if !approvalIsNever(p.ApprovalPolicy) {
		return nil, invalidParams("thread/start 必须使用禁止审批")
	}
	if p.Sandbox != "read-only" {
		return nil, invalidParams("thread/start 必须使用只读沙箱")
	}
	returnedCWD := p.CWD
	if mode == "wrong-cwd" {
		returnedCWD = filepath.Join(p.CWD, "elsewhere")
	}
	s.state.NextID++
	id := fmt.Sprintf("fake-thread-%d", s.state.NextID)
	thread := &fakeThread{ID: id, CWD: returnedCWD, Ephemeral: p.Ephemeral, Turns: []fakeTurn{}}
	if !p.Ephemeral {
		thread.Path = filepath.Join(s.dir, "sessions", id+".jsonl")
		s.state.Threads[id] = thread
		s.save()
	}
	approvalPolicy := "never"
	sandbox := map[string]any{"type": "readOnly", "networkAccess": false}
	if mode == "unsafe-thread" {
		approvalPolicy = "on-request"
		sandbox = map[string]any{"type": "workspaceWrite", "writableRoots": []any{}}
	}
	return map[string]any{
		"thread":         threadPayload(thread),
		"cwd":            returnedCWD,
		"approvalPolicy": approvalPolicy,
		"sandbox":        sandbox,
	}, nil
}

func (s *fakeStore) turnStart(params json.RawMessage, mode string, enc *json.Encoder) fakeReply {
	var p struct {
		ThreadID       string          `json:"threadId"`
		Input          []fakeContent   `json:"input"`
		ApprovalPolicy json.RawMessage `json:"approvalPolicy"`
		SandboxPolicy  struct {
			Type string `json:"type"`
		} `json:"sandboxPolicy"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return fakeReply{err: invalidParams("turn/start 参数无效")}
	}
	if !approvalIsNever(p.ApprovalPolicy) {
		return fakeReply{err: invalidParams("turn/start 必须使用禁止审批")}
	}
	if p.SandboxPolicy.Type != "readOnly" {
		return fakeReply{err: invalidParams("turn/start 必须使用只读沙箱")}
	}
	if len(p.Input) != 1 || p.Input[0].Type != "text" {
		return fakeReply{err: invalidParams("turn/start 必须携带一条文本输入")}
	}
	if mode == "rpc-turn-error" {
		return fakeReply{err: &fakeRPCError{Code: -32600, Message: "simulated turn/start rejection"}}
	}
	thread, ok := s.state.Threads[p.ThreadID]
	if !ok {
		return fakeReply{err: &fakeRPCError{Code: -32600, Message: "thread not found: " + p.ThreadID}}
	}
	s.state.NextID++
	turnID := fmt.Sprintf("fake-turn-%d", s.state.NextID)
	turn := fakeTurn{ID: turnID, Status: "inProgress"}
	if mode != "drop-message" {
		turn.Items = []fakeItem{{
			Type: "userMessage",
			ID:   turnID + "-user",
			Content: []fakeContent{
				{Type: "text", Text: p.Input[0].Text},
			},
		}}
	}
	if mode == "assistant-reply" || mode == "assistant-no-completion" {
		turn.Items = append(turn.Items, fakeItem{
			Type:    "agentMessage",
			ID:      turnID + "-assistant",
			Content: []fakeContent{{Type: "output_text", Text: envOr("AGENTREPO_FAKE_ASSISTANT_TEXT", "assistant answer")}},
		})
	}
	thread.Turns = append(thread.Turns, turn)
	s.save()
	threadID := thread.ID

	// Like the real server, send the turn/start response first and only then
	// stream turn notifications. This ordering is what proves the client keeps
	// its notification watcher alive while it waits for turn/completed.
	after := func() {
		_ = enc.Encode(map[string]any{
			"method": "turn/started",
			"params": map[string]any{"threadId": threadID, "turn": turnPayload(turn)},
		})
		switch mode {
		case "no-completion", "assistant-no-completion":
			return
		case "flood-output":
			_ = enc.Encode(map[string]any{
				"method": "warning",
				"params": map[string]any{"message": strings.Repeat("x", 1<<20)},
			})
			time.Sleep(2 * time.Second)
			return
		case "exit-mid-turn":
			time.Sleep(50 * time.Millisecond)
			os.Exit(0)
		}
		time.Sleep(50 * time.Millisecond)
		final := turn
		if mode == "turn-failed" {
			final.Status = "failed"
			final.Error = map[string]any{"message": "simulated turn failure"}
		} else {
			final.Status = "completed"
		}
		thread.Turns[len(thread.Turns)-1] = final
		s.save()
		_ = enc.Encode(map[string]any{
			"method": "turn/completed",
			"params": map[string]any{"threadId": threadID, "turn": turnPayload(final)},
		})
	}
	return fakeReply{result: map[string]any{"turn": turnPayload(turn)}, after: after}
}

func (s *fakeStore) threadResume(params json.RawMessage) (any, *fakeRPCError) {
	var p struct {
		ThreadID       string          `json:"threadId"`
		CWD            string          `json:"cwd"`
		ApprovalPolicy json.RawMessage `json:"approvalPolicy"`
		Sandbox        string          `json:"sandbox"`
		ExcludeTurns   bool            `json:"excludeTurns"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, invalidParams("thread/resume 参数无效")
	}
	if !approvalIsNever(p.ApprovalPolicy) {
		return nil, invalidParams("thread/resume 必须使用禁止审批")
	}
	if p.Sandbox != "read-only" {
		return nil, invalidParams("thread/resume 必须使用只读沙箱")
	}
	thread, ok := s.state.Threads[p.ThreadID]
	if !ok {
		return nil, &fakeRPCError{Code: -32600, Message: "no rollout found for thread id " + p.ThreadID}
	}
	payload := threadPayload(thread)
	if p.ExcludeTurns {
		payload["turns"] = []fakeTurn{}
	}
	return map[string]any{
		"thread":         payload,
		"cwd":            thread.CWD,
		"approvalPolicy": "never",
		"sandbox":        map[string]any{"type": "readOnly", "networkAccess": false},
	}, nil
}

func (s *fakeStore) turnsList(params json.RawMessage) (any, *fakeRPCError) {
	var p struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, invalidParams("thread/turns/list 参数无效")
	}
	thread, ok := s.state.Threads[p.ThreadID]
	if !ok {
		// An ephemeral thread lives only in the process that created it.
		return nil, &fakeRPCError{Code: -32600, Message: "ephemeral threads do not support thread/turns/list"}
	}
	data := make([]any, 0, len(thread.Turns))
	for _, turn := range thread.Turns {
		data = append(data, turnPayload(turn))
	}
	return map[string]any{"data": data, "nextCursor": nil}, nil
}

func threadPayload(thread *fakeThread) map[string]any {
	turns := make([]any, 0, len(thread.Turns))
	for _, turn := range thread.Turns {
		turns = append(turns, turnPayload(turn))
	}
	return map[string]any{
		"id":         thread.ID,
		"cwd":        thread.CWD,
		"path":       thread.Path,
		"ephemeral":  thread.Ephemeral,
		"cliVersion": "0.166.0",
		"turns":      turns,
	}
}

func turnPayload(turn fakeTurn) map[string]any {
	items := make([]any, 0, len(turn.Items))
	for _, item := range turn.Items {
		items = append(items, map[string]any{
			"type":    item.Type,
			"id":      item.ID,
			"content": item.Content,
			"text":    item.Text,
		})
	}
	payload := map[string]any{"id": turn.ID, "status": turn.Status, "items": items}
	if turn.Error != nil {
		payload["error"] = turn.Error
	}
	return payload
}

func approvalIsNever(raw json.RawMessage) bool {
	var v string
	return json.Unmarshal(raw, &v) == nil && v == "never"
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func testLauncher(t *testing.T, stateDir, version, mode string) func(ctx context.Context, args ...string) (*exec.Cmd, error) {
	t.Helper()
	return func(ctx context.Context, args ...string) (*exec.Cmd, error) {
		if len(args) > 0 && args[0] == "--version" {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestFakeAppServerHelper")
			cmd.Env = append(os.Environ(),
				"AGENTREPO_FAKE_APP_SERVER=1",
				"AGENTREPO_FAKE_VERSION_MODE=1",
				"AGENTREPO_FAKE_VERSION="+version,
			)
			return cmd, nil
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestFakeAppServerHelper")
		cmd.Env = append(os.Environ(),
			"AGENTREPO_FAKE_APP_SERVER=1",
			"AGENTREPO_FAKE_STATE="+stateDir,
			"AGENTREPO_FAKE_VERSION="+version,
			"AGENTREPO_FAKE_MODE="+mode,
			"AGENTREPO_FAKE_ASSISTANT_TEXT="+os.Getenv("AGENTREPO_FAKE_ASSISTANT_TEXT"),
		)
		return cmd, nil
	}
}

func readFakeState(t *testing.T, stateDir string) *fakeState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state fakeState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return &state
}

func requestMethods(state *fakeState) []string {
	methods := make([]string, 0, len(state.Requests))
	for _, req := range state.Requests {
		methods = append(methods, req.Method)
	}
	return methods
}

func assertContains(t *testing.T, got []string, want string) {
	t.Helper()
	for _, value := range got {
		if value == want {
			return
		}
	}
	t.Fatalf("%v 不包含 %q", got, want)
}

func fakeStringList(values []string) string { return strings.Join(values, ",") }
