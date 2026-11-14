// fake-agent replaces only the native CLI/model boundary. Hub, Runner, PTY,
// native parsers, checkpoint storage and handoff adapters remain production code.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}
func emit(v any) { must(json.NewEncoder(os.Stdout).Encode(v)) }
func record(path string, v any) {
	must(os.MkdirAll(filepath.Dir(path), 0700))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	must(err)
	must(json.NewEncoder(f).Encode(v))
	must(f.Sync())
	must(f.Close())
}
func native(agent, home, cwd, id string) string {
	if agent == "codex" {
		var found string
		_ = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, id+".jsonl") {
				found = p
			}
			return nil
		})
		if found != "" {
			return found
		}
		return filepath.Join(home, "sessions", "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+id+".jsonl")
	}
	encoded := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, cwd)
	return filepath.Join(home, "projects", encoded, id+".jsonl")
}
func appendTurn(agent, home, cwd, id, text string) string {
	p := native(agent, home, cwd, id)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if agent == "codex" {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			record(p, map[string]any{"type": "session_meta", "timestamp": now, "payload": map[string]any{"id": id, "cwd": cwd, "cli_version": "0.166.0", "originator": "codex_cli_rs", "source": "cli"}})
		}
		for _, role := range []string{"user", "assistant"} {
			body, kind := text, "input_text"
			if role == "assistant" {
				body, kind = "ACK:"+text, "output_text"
			}
			record(p, map[string]any{"type": "response_item", "timestamp": now, "payload": map[string]any{"type": "message", "role": role, "content": []any{map[string]string{"type": kind, "text": body}}}})
		}
		record(p, map[string]any{"type": "event_msg", "timestamp": now, "payload": map[string]string{"type": "task_complete", "last_agent_message": "ACK:" + text}})
	} else {
		for _, role := range []string{"user", "assistant"} {
			body := text
			if role == "assistant" {
				body = "ACK:" + text
			}
			message := map[string]any{"role": role, "content": body}
			if role == "assistant" {
				message["stop_reason"] = "end_turn"
			}
			record(p, map[string]any{"type": role, "sessionId": id, "cwd": cwd, "version": "2.1.316", "uuid": fmt.Sprintf("%s-%d", role, time.Now().UnixNano()), "timestamp": now, "message": message})
		}
	}
	return p
}
func option(args []string, key string) string {
	for i, a := range args {
		if a == key && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}
func main() {
	a := os.Args[1:]
	agent := "claude"
	if strings.Contains(filepath.Base(os.Args[0]), "codex") {
		agent = "codex"
	}
	if len(a) > 0 && (a[0] == "seed" || a[0] == "append") {
		if len(a) != 6 {
			panic("seed|append agent home cwd session text")
		}
		fmt.Println(appendTurn(a[1], a[2], a[3], a[4], a[5]))
		return
	}
	if len(a) == 7 && a[0] == "append-many" {
		n, err := strconv.Atoi(a[6])
		must(err)
		for i := 0; i < n; i++ {
			appendTurn(a[1], a[2], a[3], a[4], fmt.Sprintf("%s-%d", a[5], i))
		}
		return
	}
	if len(a) > 0 && a[0] == "--version" {
		if agent == "codex" {
			fmt.Println("codex-cli 0.166.0")
		} else {
			fmt.Println("2.1.316 (Claude Code)")
		}
		return
	}
	if len(a) > 0 && a[0] == "--help" {
		fmt.Println("--no-daemon --print --output-format --resume --session-id")
		return
	}
	if len(a) > 0 && a[0] == "auth" {
		emit(map[string]any{"loggedIn": true, "authMethod": "fake-integration"})
		return
	}
	if len(a) > 0 && a[0] == "login" {
		fmt.Println("Logged in using an API key")
		return
	}
	home := os.Getenv("CLAUDE_CONFIG_DIR")
	if agent == "codex" {
		home = os.Getenv("CODEX_HOME")
	}
	if home == "" {
		panic("isolated native home required")
	}
	if len(a) > 0 && a[0] == "app-server" {
		appServer(home)
		return
	}
	cwd, err := os.Getwd()
	must(err)
	id := option(a, "--resume")
	if agent == "codex" {
		id = option(a, "resume")
	}
	if id == "" {
		id = option(a, "--session-id")
	}
	resume := id != "" && (option(a, "--resume") != "" || option(a, "resume") != "")
	if id == "" {
		id = fmt.Sprintf("22222222-2222-4222-8222-%012d", time.Now().UnixNano()%1000000000000)
	}
	p := native(agent, home, cwd, id)
	if resume {
		_, err := os.Stat(p)
		must(err)
	}
	if agent == "claude" && (contains(a, "-p") || contains(a, "--print")) {
		prompt, err := io.ReadAll(os.Stdin)
		must(err)
		appendTurn(agent, home, cwd, id, string(prompt))
		emit(map[string]any{"session_id": id, "is_error": false, "subtype": "success", "result": "ACK"})
		return
	}
	record(filepath.Join(home, "fake-starts.jsonl"), map[string]any{"sessionId": id, "cwd": cwd, "pid": os.Getpid(), "resume": resume, "agent": agent})
	fmt.Println("FAKE_READY:" + id)
	s := bufio.NewScanner(os.Stdin)
	s.Buffer(make([]byte, 4096), 8<<20)
	for s.Scan() {
		text := strings.TrimSuffix(s.Text(), "\r")
		record(filepath.Join(home, "fake-inputs.jsonl"), map[string]any{"text": text, "sessionId": id, "pid": os.Getpid()})
		if strings.HasPrefix(text, "FAKE_WAIT:") {
			marker := strings.TrimPrefix(text, "FAKE_WAIT:")
			go func() {
				for {
					if _, err := os.Stat(filepath.Join(home, "release-"+marker)); err == nil {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				appendTurn(agent, home, cwd, id, marker)
				record(filepath.Join(home, "fake-events.jsonl"), map[string]string{"written": marker})
			}()
			fmt.Println("FAKE_ACK:" + text)
			continue
		}
		appendTurn(agent, home, cwd, id, text)
		fmt.Println("FAKE_ACK:" + text)
		if text == "FAKE_EXIT" {
			return
		}
	}
	must(s.Err())
}
func contains(a []string, value string) bool {
	for _, s := range a {
		if s == value {
			return true
		}
	}
	return false
}

// The real Codex adapter talks JSON-RPC to this process. Only model inference is
// deterministic: the summary is derived from the restored source transcript.
func appServer(home string) {
	var thread, cwd, summary string
	s := bufio.NewScanner(os.Stdin)
	s.Buffer(make([]byte, 4096), 16<<20)
	for s.Scan() {
		var q struct {
			ID     json.RawMessage            `json:"id"`
			Method string                     `json:"method"`
			Params map[string]json.RawMessage `json:"params"`
		}
		must(json.Unmarshal(s.Bytes(), &q))
		if len(q.ID) == 0 {
			continue
		}
		get := func(k string) string { var v string; _ = json.Unmarshal(q.Params[k], &v); return v }
		var result any
		switch q.Method {
		case "initialize":
			result = map[string]string{"userAgent": "fake/0.166.0", "platformOs": "integration"}
		case "thread/start", "thread/resume":
			thread, cwd = get("threadId"), get("cwd")
			if q.Method == "thread/start" {
				thread = "33333333-3333-4333-8333-333333333333"
			}
			if q.Method == "thread/resume" {
				if _, err := os.Stat(native("codex", home, cwd, thread)); err != nil {
					emit(map[string]any{"id": q.ID, "error": map[string]any{"code": -32602, "message": "thread not found"}})
					continue
				}
			}
			result = map[string]any{"thread": map[string]any{"id": thread, "cwd": cwd, "path": native("codex", home, cwd, thread), "turns": []any{}}, "cwd": cwd, "approvalPolicy": "never", "sandbox": map[string]any{"type": "readOnly", "networkAccess": false}}
		case "turn/start":
			if get("threadId") == "00000000-0000-0000-0000-000000000000" {
				emit(map[string]any{"id": q.ID, "error": map[string]any{"code": -32602, "message": "thread not found"}})
				continue
			}
			raw, err := os.ReadFile(native("codex", home, cwd, thread))
			must(err)
			var users []string
			for _, line := range strings.Split(string(raw), "\n") {
				var r struct {
					Payload struct {
						Role    string
						Content []struct{ Text string }
					}
				}
				_ = json.Unmarshal([]byte(line), &r)
				if r.Payload.Role == "user" {
					for _, c := range r.Payload.Content {
						users = append(users, c.Text)
					}
				}
			}
			summary = "## 主要请求和意图\n继续测试任务\n## 当前工作涉及的文件和代码片段\ntracked.txt\n## 所有用户消息\n" + strings.Join(users, "\n") + "\n## 待办任务\n继续任务\n## 正在的工作\n双 Runner 集成测试\n## 下一步建议\n在目标会话继续\n"
			result = map[string]any{"turn": map[string]string{"id": "summary-turn", "status": "inProgress"}}
		case "thread/turns/list":
			result = map[string]any{"data": []any{map[string]any{"id": "summary-turn", "status": "completed", "items": []any{map[string]any{"type": "agentMessage", "id": "answer", "text": summary}}}}, "nextCursor": nil}
		default:
			emit(map[string]any{"id": q.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
			continue
		}
		emit(map[string]any{"id": q.ID, "result": result})
		if q.Method == "turn/start" {
			emit(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": thread, "turn": map[string]string{"id": "summary-turn", "status": "completed"}}})
		}
	}
	must(s.Err())
}
