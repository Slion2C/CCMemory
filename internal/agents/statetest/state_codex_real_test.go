package statetest

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	codex "agentrepo/internal/agents/codex"
	command "agentrepo/internal/agents/command"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

// TestRealCodexStateResume is an opt-in, offline native-decoder check. It
// restores a real rollout through Export/Stage/Plan/Apply and asks the installed
// app-server to resume it. It submits no turn and copies no authentication or
// configuration files. It does not constitute authenticated or cross-machine
// acceptance; the target auth gate is deliberately stubbed for this test.
func TestRealCodexStateResume(t *testing.T) {
	if os.Getenv("AGENTREPO_REAL_CODEX_PROBE") != "1" {
		t.Skip("set AGENTREPO_REAL_CODEX_PROBE=1 and AGENTREPO_CODEX_SOURCE_FILE")
	}
	sourcePath := os.Getenv("AGENTREPO_CODEX_SOURCE_FILE")
	if sourcePath == "" {
		t.Fatal("AGENTREPO_CODEX_SOURCE_FILE is required")
	}
	a := codex.State{}
	home, err := a.ResolveHome(os.Getenv("AGENTREPO_CODEX_SOURCE_HOME"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	line, err := agentstate.ReadLine(bufio.NewReader(f))
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	var envelope codex.CodexEnvelope
	var meta codex.CodexMeta
	if json.Unmarshal(line, &envelope) != nil || json.Unmarshal(envelope.Payload, &meta) != nil {
		t.Fatal("invalid source metadata")
	}
	sourceInfo, err := os.Stat(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	sourceHash, err := agentstate.HashFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := a.Layout(sessions.Session{Agent: codex.CodexAgent, ID: meta.ID, File: sourcePath, Home: home})
	if err != nil {
		t.Fatal(err)
	}
	sourceFiles, _, err := a.Collect(layout)
	if err != nil {
		t.Fatal(err)
	}
	sourceHashes := map[string]string{}
	for _, f := range sourceFiles {
		digest, err := agentstate.HashFile(f.NativePath)
		if err != nil {
			t.Fatal(err)
		}
		sourceHashes[f.NativePath] = digest
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	cas := newFakeCAS(t)
	r, err := testStateEngine().Export(ctx, sessions.Session{Agent: codex.CodexAgent, ID: meta.ID, Key: sessions.Key(codex.CodexAgent, meta.ID), File: sourcePath, Home: home, CWD: meta.CWD}, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := testStateEngine().Stage(ctx, r.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	bin := os.Getenv("AGENTREPO_CODEX_BIN")
	target, err := testStateEngine().ProbeTargetFor(ctx, codex.CodexAgent, bin, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target.CWD = t.TempDir()
	target.AuthReady = true // decoder-only test; production must use the real probe result
	plan, err := testStateEngine().PlanRestore(r.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(ctx, plan); err != nil {
		t.Fatal(err)
	}
	call := codexNativeRPC(t, ctx, bin, target.Home)
	result := call(2, "thread/resume", map[string]any{"threadId": meta.ID, "cwd": plan.Target.CWD, "approvalPolicy": "on-request", "sandbox": "read-only"})
	var resumed struct {
		Thread struct {
			ID    string `json:"id"`
			CWD   string `json:"cwd"`
			Turns []struct {
				Items []struct {
					Type string `json:"type"`
				} `json:"items"`
			} `json:"turns"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(result, &resumed); err != nil {
		t.Fatal(err)
	}
	if resumed.Thread.ID != meta.ID || resumed.Thread.CWD != plan.Target.CWD {
		t.Fatal("native identity or cwd changed")
	}
	users := 0
	for _, turn := range resumed.Thread.Turns {
		for _, item := range turn.Items {
			if item.Type == "userMessage" {
				users++
			}
		}
	}
	if users == 0 {
		t.Fatal("native resume did not load any historical user messages")
	}
	// Clone the original CAS objects into a second isolated home. Native
	// thread/resume + paginated full items is the baseline; the source home is
	// never opened by an app-server or modified for this comparison.
	baselineHome := t.TempDir()
	for _, f := range r.Manifest.Files {
		data, err := os.ReadFile(filepath.Join(cas.dir, f.SHA256))
		if err != nil {
			t.Fatal(err)
		}
		rel, err := codex.CodexTargetRel(r.Manifest, f.Path)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(baselineHome, filepath.FromSlash(rel)), string(data))
	}
	baselineCall := codexNativeRPC(t, ctx, bin, baselineHome)
	baselineCall(2, "thread/resume", map[string]any{"threadId": meta.ID, "cwd": plan.Target.CWD, "approvalPolicy": "on-request", "sandbox": "read-only"})
	baselineHistory := listFullNativeCodexTurns(t, baselineCall, meta.ID)
	restoredHistory := listFullNativeCodexTurns(t, call, meta.ID)
	if !reflect.DeepEqual(baselineHistory, restoredHistory) {
		t.Fatalf("native full history differs from the original dependency closure: baselineTurns=%d restoredTurns=%d", len(baselineHistory), len(restoredHistory))
	}
	for _, f := range sourceFiles {
		info, err := os.Stat(f.NativePath)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := agentstate.HashFile(f.NativePath)
		if err != nil || digest != sourceHashes[f.NativePath] || !info.ModTime().Equal(f.ModTime) {
			t.Fatal("a source dependency changed")
		}
	}
	after, err := os.Stat(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	afterHash, err := agentstate.HashFile(sourcePath)
	if err != nil || afterHash != sourceHash || !after.ModTime().Equal(sourceInfo.ModTime()) {
		t.Fatal("source transcript changed")
	}
	if _, err := os.Stat(filepath.Join(target.Home, "auth.json")); !os.IsNotExist(err) {
		t.Fatal("target unexpectedly contains an auth file")
	}
	t.Log(fmt.Sprintf("native decoder passed: writer=%s target=%s files=%d fullTurns=%d historicalUsers=%d fullHistorySHA256=%x; auth gate stubbed, no turn submitted", meta.Version, target.AgentVersion, len(r.Manifest.Files), len(restoredHistory), users, sha256.Sum256(mustJSON(t, restoredHistory))))
}

func listFullNativeCodexTurns(t *testing.T, call func(int, string, any) json.RawMessage, threadID string) []json.RawMessage {
	t.Helper()
	var turns []json.RawMessage
	var cursor *string
	seen := map[string]bool{}
	for id := 100; id < 10000; id++ {
		params := map[string]any{"threadId": threadID, "limit": 2, "itemsView": "full", "sortDirection": "asc"}
		if cursor != nil {
			params["cursor"] = *cursor
		}
		raw := call(id, "thread/turns/list", params)
		var page struct {
			Data []json.RawMessage `json:"data"`
			Next *string           `json:"nextCursor"`
		}
		if json.Unmarshal(raw, &page) != nil {
			t.Fatal("invalid native history page")
		}
		for _, rawTurn := range page.Data {
			// Preserve exact item values and IDs, while canonicalizing JSON key order.
			var turn struct {
				ID    string            `json:"id"`
				Items []json.RawMessage `json:"items"`
			}
			if json.Unmarshal(rawTurn, &turn) != nil {
				t.Fatal("invalid native turn")
			}
			var canonical any
			dec := json.NewDecoder(strings.NewReader(string(mustJSON(t, turn))))
			dec.UseNumber()
			if dec.Decode(&canonical) != nil {
				t.Fatal("invalid native items")
			}
			turns = append(turns, mustJSON(t, canonical))
		}
		if page.Next == nil {
			return turns
		}
		if seen[*page.Next] {
			t.Fatal("native history cursor cycle")
		}
		seen[*page.Next] = true
		cursor = page.Next
	}
	t.Fatal("native history pagination did not terminate")
	return nil
}

func codexNativeRPC(t *testing.T, parent context.Context, bin, home string) func(int, string, any) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	a := codex.State{}
	program, err := command.Resolve(codex.CodexAgent, bin)
	if err != nil {
		t.Fatal(err)
	}
	program, args, err := command.Program(program, "app-server")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Env = a.ProbeEnv(os.Environ(), home)
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 500 * time.Millisecond
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); cancel(); _ = cmd.Wait() })
	type response struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	responses := make(chan response)
	go func() {
		defer close(responses)
		dec := json.NewDecoder(io.LimitReader(stdout, 64<<20))
		for {
			var r response
			if dec.Decode(&r) != nil {
				return
			}
			select {
			case responses <- r:
			case <-ctx.Done():
				return
			}
		}
	}()
	encoder := json.NewEncoder(stdin)
	call := func(id int, method string, params any) json.RawMessage {
		t.Helper()
		if err := encoder.Encode(map[string]any{"id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case <-ctx.Done():
				t.Fatal("native app-server timed out")
				return nil
			case response, ok := <-responses:
				if !ok {
					t.Fatal("native app-server closed its output")
					return nil
				}
				if response.ID != id {
					continue
				}
				if response.Error != nil {
					t.Fatalf("native %s failed with code %d", method, response.Error.Code)
				}
				return response.Result
			}
		}
	}
	call(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "agentrepo_state_probe", "version": "0.1.0"}})
	if err := encoder.Encode(map[string]string{"method": "initialized"}); err != nil {
		t.Fatal(err)
	}
	return call
}
