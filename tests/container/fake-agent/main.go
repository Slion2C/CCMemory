// fake-agent speaks the supported Claude native file format, not a model API.
// It is a separate process under the real Worker/PTY and survives no stop.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const cwd = "/workspace/demo"
const home = "/native/claude"

func id(n int) string { return fmt.Sprintf("11111111-1111-4111-8111-%012d", n) }
func transcript(h, dir, session string) string {
	encoded := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, dir)
	return filepath.Join(h, "projects", encoded, session+".jsonl")
}
func appendRecord(path, dir, session, text string) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		panic(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(map[string]any{
		"type": "user", "sessionId": session, "cwd": dir, "version": "2.1.316",
		"uuid": fmt.Sprintf("record-%d", time.Now().UnixNano()), "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]string{"role": "user", "content": text},
	}); err != nil {
		panic(err)
	}
	if err := f.Sync(); err != nil {
		panic(err)
	}
}
func main() {
	a := os.Args[1:]
	if len(a) > 0 {
		switch a[0] {
		case "--version":
			fmt.Println("2.1.316 (Claude Code E2E fake)")
			return
		case "auth":
			fmt.Println(`{"loggedIn":true,"authMethod":"e2e-fake"}`)
			return
		case "seed":
			if _, err := os.Stat("/native/.seeded"); err == nil {
				return
			}
			n, _ := strconv.Atoi(a[1])
			for i := 1; i <= n; i++ {
				appendRecord(transcript(home, cwd, id(i)), cwd, id(i), fmt.Sprintf("E2E imported session %02d", i))
			}
			if err := os.WriteFile("/native/.seeded", []byte("seeded\n"), 0600); err != nil {
				panic(err)
			}
			return
		case "append":
			appendRecord(transcript(home, cwd, id(1)), cwd, id(1), a[1])
			return
		case "discover":
			appendRecord(transcript(home, cwd, id(80)), cwd, id(80), "E2E requested scan candidate")
			return
		case "starts":
			raw, _ := os.ReadFile("/state/fake-starts.jsonl")
			fmt.Print(string(raw))
			return
		}
	}
	dir, _ := os.Getwd()
	h := os.Getenv("CLAUDE_CONFIG_DIR")
	session := "22222222-2222-4222-8222-222222222222"
	for i := 0; i+1 < len(a); i++ {
		if a[i] == "--resume" {
			session = a[i+1]
		}
	}
	path := transcript(h, dir, session)
	if len(a) > 0 && a[0] == "--resume" {
		if _, err := os.Stat(path); err != nil {
			panic("resume file missing: " + path)
		}
	}
	f, err := os.OpenFile("/state/fake-starts.jsonl", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	_ = json.NewEncoder(f).Encode(map[string]any{"sessionId": session, "cwd": dir, "home": h, "pid": os.Getpid()})
	_ = f.Close()
	fmt.Println("E2E_FAKE_READY", session)
	s := bufio.NewScanner(os.Stdin)
	for s.Scan() {
		appendRecord(path, dir, session, s.Text())
		fmt.Println("E2E_ECHO:" + s.Text())
	}
}
