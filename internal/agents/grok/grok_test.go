package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

func TestGrokTranscriptAndState(t *testing.T) {
	home := t.TempDir()
	srcCWD := filepath.Join(t.TempDir(), "repo-alpha")
	dstCWD := filepath.Join(t.TempDir(), "repo-beta")
	id := "0194b4d2-8c7a-7b30-9f11-123456789abc"

	sessionDir := filepath.Join(SessionDir(home, srcCWD), id)
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	summaryBytes, _ := json.MarshalIndent(map[string]any{
		"info": map[string]any{
			"id":  id,
			"cwd": srcCWD,
		},
		"generated_title": "Fix login bug",
	}, "", "  ")
	summaryPath := filepath.Join(sessionDir, summaryFileName)
	if err := os.WriteFile(summaryPath, append(summaryBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	updates := strings.Join([]string{
		`{"timestamp":1700000000,"method":"session/update","params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"Fix login"}}}}`,
		`{"timestamp":1700000001,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"call_1","toolName":"read_file","status":"in_progress","rawInput":{"path":"main.go"}}}}`,
		`{"timestamp":1700000002,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"call_1","status":"completed","rawOutput":{"text":"ok"}}}}`,
		`{"timestamp":1700000003,"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done"}}}}`,
	}, "\n") + "\n"
	updatesPath := filepath.Join(sessionDir, updatesFileName)
	if err := os.WriteFile(updatesPath, []byte(updates), 0o600); err != nil {
		t.Fatal(err)
	}

	tr := Transcript{}
	rel, err := filepath.Rel(tr.RootDir(home), updatesPath)
	if err != nil || !tr.Match(rel) {
		t.Fatalf("Match(%q) = false (err=%v)", rel, err)
	}
	info, warns, err := tr.Inspect(updatesPath, int64(len(updates)))
	if err != nil || len(warns) != 0 {
		t.Fatalf("Inspect = %+v warns=%+v err=%v", info, warns, err)
	}
	if info.ID != id || info.CWD != srcCWD || info.Title != "Fix login bug" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if state := tr.DeriveTurnState([]byte(updates)); state != sessions.TurnIdle {
		t.Fatalf("DeriveTurnState = %q, want idle", state)
	}

	st := State{}
	ver, ok := st.ParseVersion("grok 1.0.88 (2fe3608f7398)")
	if !ok || ver.String() != "1.0.88" || !agentstate.VersionInRange(st, ver) {
		t.Fatalf("ParseVersion failed: %v %v", ver, ok)
	}
	if auth, _ := st.ParseAuth("You are not authenticated.\nAvailable models:\n  * grok-4.6\n"); auth.Ready {
		t.Fatalf("expected unauthenticated auth status, got %+v", auth)
	}
	if auth, _ := st.ParseAuth("Default model: grok-4.6\nAvailable models:\n  * grok-4.6\n"); !auth.Ready {
		t.Fatalf("expected authenticated auth status, got %+v", auth)
	}

	layout, err := st.Layout(sessions.Session{Agent: Agent, ID: id, Home: home, File: updatesPath})
	if err != nil {
		t.Fatalf("Layout: %v", err)
	}
	files, _, err := st.Collect(layout)
	if err != nil || len(files) != 2 {
		t.Fatalf("Collect = %d files, err=%v", len(files), err)
	}
	var dst bytes.Buffer
	if _, err := st.Rewrite(context.Background(), &dst, bytes.NewReader(summaryBytes), agentstate.RewriteOptions{
		SourceCWD: srcCWD,
		TargetCWD: dstCWD,
	}); err != nil {
		t.Fatalf("Rewrite summary: %v", err)
	}
	var rewritten Summary
	if err := json.Unmarshal(dst.Bytes(), &rewritten); err != nil {
		t.Fatalf("unmarshal rewritten summary: %v", err)
	}
	if rewritten.resolvedCWD() != dstCWD {
		t.Fatalf("rewritten summary cwd = %q, want %q", rewritten.resolvedCWD(), dstCWD)
	}
}

// TestGrokNativeTurnRecords covers the record shapes a real Grok 1.0.88
// session writes: xAI-specific bookkeeping types must not look unsupported,
// turn_completed must close the turn, and every recognized update must carry a
// CLI version so checkpoint capture does not fail the version gate.
func TestGrokNativeTurnRecords(t *testing.T) {
	lines := []string{
		`{"timestamp":1795327000,"timestamp_us":1795327000123456,"method":"session/update","params":{"sessionId":"01a201d7-a941-7542-8042-a2621464d7b4","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"Reply with exactly: pong"}}}}`,
		`{"timestamp":1795327001,"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"pong"}}}}`,
		`{"timestamp":1795327002,"method":"_x.ai/session/update","params":{"update":{"sessionUpdate":"hook_execution","event_name":"stop","runs":[]}}}`,
		`{"timestamp":1795327003,"method":"_x.ai/session/update","params":{"update":{"sessionUpdate":"turn_completed","prompt_id":"p1","stop_reason":"end_turn"}}}`,
		`{"timestamp":1795327004,"method":"_x.ai/session/update","params":{"update":{"sessionUpdate":"retry_state","type":"retrying","attempts":1}}}`,
	}
	tr := Transcript{}
	for i, line := range lines {
		msgs, warns := tr.Decode([]byte(line))
		if len(warns) != 0 {
			t.Fatalf("line %d (%q) produced warnings: %v", i, line, warns)
		}
		switch i {
		case 0:
			if len(msgs) != 1 || msgs[0].Role != "user" || msgs[0].Text != "Reply with exactly: pong" {
				t.Fatalf("user decode = %+v", msgs)
			}
		case 1:
			if len(msgs) != 1 || msgs[0].Role != "assistant" || msgs[0].Text != "pong" {
				t.Fatalf("assistant decode = %+v", msgs)
			}
		default:
			if len(msgs) != 0 {
				t.Fatalf("bookkeeping line %d decoded as %+v", i, msgs)
			}
		}
	}

	if !TurnEnded([]byte(lines[3])) {
		t.Fatal("TurnEnded(turn_completed) = false")
	}
	if TurnEnded([]byte(lines[2])) {
		t.Fatal("TurnEnded(hook_execution) = true, want false")
	}
	tail := []byte(lines[0] + "\n" + lines[1] + "\n" + lines[2] + "\n" + lines[3] + "\n")
	if state := tr.DeriveTurnState(tail); state != sessions.TurnIdle {
		t.Fatalf("DeriveTurnState(after turn_completed) = %q, want idle", state)
	}

	st := State{}
	for _, line := range lines {
		info, err := st.RecordInfo([]byte(line))
		if err != nil {
			t.Fatalf("RecordInfo(%q): %v", line, err)
		}
		if info.Version != MinCLIVersion {
			t.Fatalf("RecordInfo(%q).Version = %q, want %q", line, info.Version, MinCLIVersion)
		}
	}
	if got := EncodeSessionDir(`E:\project\AgentRepo`); got != "E%3A%5Cproject%5CAgentRepo" {
		t.Fatalf("EncodeSessionDir = %q", got)
	}
}

// TestGrokMainRewriteWithoutCWD covers restore planning: Grok's main transcript
// carries no cwd, so a validated update stream must still report the relocated
// cwd the engine requires, leaving the bytes untouched.
func TestGrokMainRewriteWithoutCWD(t *testing.T) {
	src := []byte(`{"timestamp":1,"method":"session/update","params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hi"}}}}` + "\n")
	var dst bytes.Buffer
	stats, err := RewriteState(context.Background(), &dst, bytes.NewReader(src), agentstate.RewriteOptions{
		SourceCWD: `E:\old`,
		TargetCWD: `E:\new`,
	})
	if err != nil {
		t.Fatalf("RewriteState: %v", err)
	}
	if !stats.HasCWD() {
		t.Fatal("main transcript rewrite did not report a relocated cwd")
	}
	if !bytes.Equal(dst.Bytes(), src) {
		t.Fatalf("cwd-free transcript bytes changed: %q", dst.String())
	}
}
