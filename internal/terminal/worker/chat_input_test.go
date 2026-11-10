package worker

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/terminal"
	"github.com/aymanbagabas/go-pty"
)

type chatRecordingPTY struct {
	pty.Pty
	mu     sync.Mutex
	bytes  bytes.Buffer
	writes []time.Time
}

func (p *chatRecordingPTY) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes = append(p.writes, time.Now())
	return p.bytes.Write(b)
}
func (p *chatRecordingPTY) output() string { p.mu.Lock(); defer p.mu.Unlock(); return p.bytes.String() }

func TestStructuredChatInputApprovalReceiptsAndPaste(t *testing.T) {
	spec := writeLaunchSpec(t, t.TempDir(), terminal.Spec{ID: strings.Repeat("a", 32)})
	p := &chatRecordingPTY{}
	b := newBridge(p, 80, 24, false)
	ch, ep, err := listenWorkerChannel(b, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	send := func(id, kind, text string) int {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"id": id, "kind": kind, "text": text})
		req, _ := http.NewRequest(http.MethodPost, "http://"+ep.Address+"/input", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	b.activity = "awaiting_approval"
	if got := send("blocked", "prompt", "hello"); got != 409 {
		t.Fatalf("approval prompt=%d", got)
	}
	if p.output() != "" {
		t.Fatal("blocked prompt reached PTY")
	}
	if got := send("interrupt", "interrupt", ""); got != 204 {
		t.Fatalf("interrupt=%d", got)
	}
	if p.output() != "\x03" {
		t.Fatalf("interrupt bytes=%q", p.output())
	}
	b.mu.Lock()
	b.activity = "thinking"
	b.ring = []byte("\x1b[?2004h")
	b.mu.Unlock()
	if got := send("blocked", "prompt", "hello\nworld"); got != 204 {
		t.Fatalf("retry after approval=%d", got)
	}
	want := "\x03\x1b[200~hello\nworld\x1b[201~\r"
	if p.output() != want {
		t.Fatalf("paste=%q", p.output())
	}
	// Successful requests deduplicate even if paste mode and approval changed.
	b.mu.Lock()
	b.activity = "awaiting_approval"
	b.ring = []byte("\x1b[?2004l")
	b.mu.Unlock()
	if got := send("blocked", "prompt", "hello\nworld"); got != 204 {
		t.Fatalf("successful retry=%d", got)
	}
	if p.output() != want {
		t.Fatal("duplicate wrote twice")
	}
	if got := send("blocked", "prompt", "different"); got != 409 {
		t.Fatalf("changed payload=%d", got)
	}
	if got := send("blocked", "interrupt", ""); got != 409 {
		t.Fatalf("changed kind=%d", got)
	}
	b.mu.Lock()
	b.activity = "idle"
	b.mu.Unlock()
	if got := send("raw-paste", "prompt", "raw prompt"); got != 204 {
		t.Fatalf("raw prompt=%d", got)
	}
	p.mu.Lock()
	// Both bracketed and raw paste must settle before Enter; Codex's paste
	// detector suppresses an Enter received within 120ms of a burst.
	if len(p.writes) != 5 || p.writes[2].Sub(p.writes[1]) < 120*time.Millisecond || p.writes[4].Sub(p.writes[3]) < 120*time.Millisecond {
		t.Fatalf("submit keys were not separated from paste: %v", p.writes)
	}
	p.mu.Unlock()
	b.inputMu.Lock()
	b.paused = true
	b.inputMu.Unlock()
	if got := send("paused", "interrupt", ""); got != 409 {
		t.Fatalf("paused=%d", got)
	}
}
