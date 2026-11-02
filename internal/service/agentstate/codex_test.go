package agentstate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/local"
)

func codexFixture(t *testing.T) (model.Session, string) {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "2026", "11", "01", "rollout-2026-11-01T12-00-00-"+testSessionID+".jsonl")
	record := func(typ string, payload any) string {
		b, err := json.Marshal(map[string]any{"timestamp": "2026-11-01T04:00:00Z", "type": typ, "payload": payload})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\r\n"
	}
	data := record("session_meta", map[string]any{
		"id": testSessionID, "cwd": testCWD, "cli_version": "0.166.0",
		"originator": "codex_cli_rs", "source": "cli", "timestamp": "2026-11-01T04:00:00Z",
		"model_provider": "openai", "base_instructions": map[string]string{"text": "test instructions"},
	}) + "\r\n" + record("turn_context", map[string]any{"cwd": testCWD, "model": "test-model", "effort": "high", "nested": map[string]string{"cwd": testCWD}}) +
		record("response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]string{"type": "input_text", "text": "sentinel-token: remember E:\\project\\AgentRepo"}}}) +
		record("response_item", map[string]any{"type": "function_call", "name": "exec_command", "arguments": `{"cwd":"E:\\project\\AgentRepo"}`}) +
		record("event_msg", map[string]any{"type": "task_complete", "last_agent_message": "done", "cwd": testCWD})
	writeTestFile(t, path, data)
	return model.Session{Key: local.Key(CodexAgent, testSessionID), ID: testSessionID, Agent: CodexAgent, Home: home, File: path, CWD: testCWD}, data
}

func codexExportStaged(t *testing.T) (ExportResult, Staged, Target) {
	t.Helper()
	s, _ := codexFixture(t)
	cas := newFakeCAS(t)
	r, err := Export(context.Background(), s, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := Stage(context.Background(), r.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	target := targetFor(t, t.TempDir())
	target.AgentVersion = "0.166.0"
	return r, staged, target
}

func TestCodexExportRestoreRoundTrip(t *testing.T) {
	s, data := codexFixture(t)
	writeTestFile(t, filepath.Join(s.Home, "auth.json"), `{"token":"must-not-upload"}`)
	writeTestFile(t, filepath.Join(s.Home, "config.toml"), `model = "private-model"`)
	writeTestFile(t, filepath.Join(s.Home, "state_5.sqlite"), "private-index")
	before := fileSnapshot(t, s.Home)
	cas := newFakeCAS(t)
	r, err := Export(context.Background(), s, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, fileSnapshot(t, s.Home)) {
		t.Fatal("export modified source bytes or timestamps")
	}
	if len(r.Manifest.Files) != 1 || len(cas.uploads) != 2 || r.Manifest.Agent != CodexAgent || r.Manifest.SourceCWD != testCWD || r.Manifest.CLIVersion != "0.166.0" {
		t.Fatalf("unexpected package: %+v uploads=%v", r.Manifest, cas.uploads)
	}
	manifest, err := ReadManifest(r.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := Stage(context.Background(), manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	target := targetFor(t, filepath.Join(t.TempDir(), "目标 workspace"))
	if err := os.MkdirAll(target.CWD, 0o700); err != nil {
		t.Fatal(err)
	}
	target.AgentVersion = "0.166.0"
	writeTestFile(t, filepath.Join(target.Home, "auth.json"), "target-only-token")
	targetBefore := fileSnapshot(t, target.Home)
	plan, err := PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(targetBefore, fileSnapshot(t, target.Home)) {
		t.Fatal("planning wrote target files")
	}
	if err := ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(data, `"cwd":"E:\\project\\AgentRepo","id"`, `"cwd":`+string(mustJSON(t, plan.Target.CWD))+`,"id"`, 1)
	// Independent byte-level expectation: only metadata and turn_context move.
	want = strings.Replace(want, `"cwd":"E:\\project\\AgentRepo","effort"`, `"cwd":`+string(mustJSON(t, plan.Target.CWD))+`,"effort"`, 1)
	got := readTestFile(t, plan.Files[0].Dst)
	if got != want || got == data {
		t.Fatal("restored transcript was not relocated")
	}
	if strings.Count(got, "\r\n") != strings.Count(data, "\r\n") {
		t.Fatal("CRLF changed")
	}
	if !strings.Contains(got, `"nested":{"cwd":"E:\\project\\AgentRepo"}`) || !strings.Contains(got, `sentinel-token: remember E:\\project\\AgentRepo`) || !strings.Contains(got, `"effort":"high"`) {
		t.Fatal("historical paths or model settings changed")
	}
	if readTestFile(t, filepath.Join(target.Home, "auth.json")) != "target-only-token" {
		t.Fatal("target credentials changed")
	}
	if err := ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	again, err := PlanRestore(manifest, staged, target)
	if err != nil || !again.Files[0].Skip {
		t.Fatalf("idempotent plan: %+v %v", again, err)
	}
	// Imported native sessions must also be discoverable by the existing UI.
	catalog := local.New([]model.Root{{Agent: CodexAgent, Home: target.Home}})
	items, _ := catalog.Refresh()
	if len(items) != 1 || items[0].ID != s.ID || items[0].CWD != plan.Target.CWD {
		t.Fatalf("imported catalog: %+v", items)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCodexExportRejectsIncompleteOrDependentRollouts(t *testing.T) {
	cases := []struct {
		name   string
		change func(string) string
		want   error
	}{
		{"missing metadata", func(s string) string { return strings.Join(strings.Split(s, "\r\n")[1:], "\r\n") }, ErrIncompleteTranscript},
		{"identity", func(s string) string {
			return strings.ReplaceAll(s, testSessionID, "ffffffff-1111-4222-8333-444455556666")
		}, ErrSessionMismatch},
		{"writer version", func(s string) string { return strings.Replace(s, "0.166.0", "0.167.0", 1) }, ErrCLIVersionUnsupported},
		{"history base", func(s string) string {
			return strings.Replace(s, `"originator":`, `"history_base":{"thread_id":"ffffffff-1111-4222-8333-444455556666","end_ordinal_exclusive":8,"end_byte_offset":1024},"originator":`, 1)
		}, ErrCodexDependency},
		{"unknown history mode", func(s string) string {
			return strings.Replace(s, `"originator":`, `"history_mode":"future","originator":`, 1)
		}, ErrCodexDependency},
		{"subagent", func(s string) string {
			return strings.Replace(s, `"originator":`, `"agent_path":"/root/child","originator":`, 1)
		}, ErrCodexDependency},
		{"unknown record", func(s string) string { return s + `{"type":"future_base","payload":{}}` + "\n" }, ErrCodexDependency},
		{"partial tail", func(s string) string { return s + `{"type":` }, ErrIncompleteTranscript},
		{"corrupt middle", func(s string) string { return strings.Replace(s, "\r\n\r\n", "\r\n{bad}\r\n", 1) }, ErrIncompleteTranscript},
		{"local attachment", func(s string) string {
			return s + `{"type":"response_item","payload":{"type":"message","content":[{"type":"local_image","path":"C:/private/image.png"}]}}` + "\n"
		}, ErrCodexDependency},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, data := codexFixture(t)
			writeTestFile(t, s.File, tc.change(data))
			cas := newFakeCAS(t)
			_, err := Export(context.Background(), s, cas.upload)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if len(cas.uploads) != 0 {
				t.Fatalf("invalid source was uploaded: %v", cas.uploads)
			}
		})
	}
}

func TestCodexRestoreBlocksConflictsAndChangedIdentity(t *testing.T) {
	r, staged, target := codexExportStaged(t)
	plan, err := PlanRestore(r.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, plan.Files[0].Dst, "existing session")
	if _, err := PlanRestore(r.Manifest, staged, target); !errors.Is(err, ErrTargetCollision) {
		t.Fatalf("collision: %v", err)
	}
	if err := ApplyRestore(context.Background(), plan); !errors.Is(err, ErrTargetCollision) {
		t.Fatalf("late collision: %v", err)
	}
	if got := readTestFile(t, plan.Files[0].Dst); got != "existing session" {
		t.Fatal("overwrote existing session")
	}
	// Rehashing an altered object must not bypass its declared native identity.
	data := readTestFile(t, plan.Files[0].Source)
	writeTestFile(t, plan.Files[0].Source, strings.ReplaceAll(data, testSessionID, "ffffffff-1111-4222-8333-444455556666"))
	digest, err := hashFile(plan.Files[0].Source)
	if err != nil {
		t.Fatal(err)
	}
	r.Manifest.Files[0].SHA256 = digest
	target.Home = t.TempDir()
	if _, err := PlanRestore(r.Manifest, staged, target); !errors.Is(err, ErrSessionMismatch) {
		t.Fatalf("identity: %v", err)
	}
}

func TestCodexManifestRejectsEscapingAndWrongFiles(t *testing.T) {
	r, _, _ := codexExportStaged(t)
	for _, path := range []string{"../auth.json", "auth.json", "sessions/2026/11/01/auth.json", "sessions/2026/13/01/rollout-x-" + testSessionID + ".jsonl", "sessions/2026/11/01/rollout-x-ffffffff-1111-4222-8333-444455556666.jsonl"} {
		m := r.Manifest
		m.Files = []File{{Path: path, Kind: KindTranscript, SHA256: r.Manifest.Files[0].SHA256}}
		if err := ValidateManifest(m); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
}

func TestCodexRestoreRejectsAnotherPathForSameIdentity(t *testing.T) {
	for _, filename := range []string{"rollout-other-" + testSessionID + ".jsonl", "rollout-other-ffffffff-1111-4222-8333-444455556666.jsonl"} {
		t.Run(filename, func(t *testing.T) {
			r, staged, target := codexExportStaged(t)
			plan, err := PlanRestore(r.Manifest, staged, target)
			if err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(target.Home, "sessions", "2026", "10", "31", filename)
			writeTestFile(t, other, readTestFile(t, staged.Files[r.Manifest.Files[0].Path]))
			before := fileSnapshot(t, target.Home)
			if _, err := PlanRestore(r.Manifest, staged, target); !errors.Is(err, ErrTargetCollision) {
				t.Fatalf("plan: %v", err)
			}
			if err := ApplyRestore(context.Background(), plan); !errors.Is(err, ErrTargetCollision) {
				t.Fatalf("apply: %v", err)
			}
			if !reflect.DeepEqual(before, fileSnapshot(t, target.Home)) {
				t.Fatal("blocked import modified target")
			}
		})
	}
}

func TestCodexRewritePreservesOpaqueBytesAndRejectsDuplicateKeys(t *testing.T) {
	s, data := codexFixture(t)
	data = "\xef\xbb\xbf" + strings.ReplaceAll(data, `"timestamp":`, `"opaque": 1.2300, "timestamp": `)
	var out bytes.Buffer
	_, err := (codexAdapter{}).Rewrite(context.Background(), &out, strings.NewReader(data), RewriteOptions{SessionID: s.ID, SourceCWD: testCWD, TargetCWD: testCWD})
	if err != nil || out.String() != data {
		t.Fatalf("same-cwd rewrite changed bytes: %v", err)
	}
	for _, broken := range []string{
		strings.Replace(data, `"type":"session_meta"`, `"type":"response_item","type":"session_meta"`, 1),
		strings.Replace(data, `"id":`, `"cwd":"D:/other","id":`, 1),
	} {
		_, err := (codexAdapter{}).Rewrite(context.Background(), io.Discard, strings.NewReader(broken), RewriteOptions{SessionID: s.ID, SourceCWD: testCWD, TargetCWD: testCWD})
		if !errors.Is(err, ErrIncompleteTranscript) {
			t.Fatalf("duplicate key: %v", err)
		}
	}
}
