package agy

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/sessions"
)

func TestTranscriptMaterializeInspectDecodeAndTurnState(t *testing.T) {
	home := t.TempDir()
	derivedDir := t.TempDir()

	idMain := "11111111-1111-4111-8111-111111111111"
	idSub := "22222222-2222-4222-8222-222222222222"
	idIDE := "33333333-3333-4333-8333-333333333333"
	idCold := "44444444-4444-4444-8444-444444444444"

	cwdMain := filepath.Join(t.TempDir(), "repo-main")
	cwdCold := filepath.Join(t.TempDir(), "repo-cold")

	createTestConversationDB(t, home, idMain, cwdMain)
	createTestConversationDB(t, home, idSub, cwdMain)
	createTestConversationDB(t, home, idCold, cwdCold)

	writeTestNativeTranscript(t, home, idMain, []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-19T10:00:00Z","content":"<USER_REQUEST>\nFix the bug\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nlocal time\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-19T10:00:01Z","tool_calls":[{"name":"view_file","args":{"Path":"main.go"}}]}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-11-19T10:00:02Z","content":"package main"}`,
		`{"step_index":3,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":"2026-11-19T10:00:03Z","content":"compacted"}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-19T10:00:04Z","content":"All fixed."}`,
	})
	writeTestNativeTranscript(t, home, idCold, []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-19T10:05:00Z","content":"<USER_REQUEST>\nCold restored prompt\n</USER_REQUEST>"}`,
	})

	// Build conversation_summaries.db with main, subagent, and IDE rows (idCold omitted).
	sumPath := filepath.Join(home, summariesDBFile)
	db, err := sql.Open("sqlite", filepath.ToSlash(sumPath))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT NOT NULL DEFAULT "",
		preview TEXT NOT NULL DEFAULT "",
		workspace_uris TEXT NOT NULL,
		parent_conversation_id TEXT NOT NULL DEFAULT "",
		last_modified_time TEXT NOT NULL DEFAULT "",
		app_data_dir TEXT NOT NULL DEFAULT ""
	)`)
	if err != nil {
		t.Fatal(err)
	}
	urisMain, _ := json.Marshal([]string{pathToFileURI(cwdMain)})
	_, err = db.Exec(`INSERT INTO conversation_summaries VALUES
		(?, 'Main Title', 'preview', ?, '', '2026-11-19T10:00:04Z', 'antigravity-cli'),
		(?, 'Subagent', '', ?, ?, '2026-11-19T10:00:04Z', 'antigravity-cli'),
		(?, 'IDE Session', '', ?, '', '2026-11-19T10:00:04Z', 'antigravity')`,
		idMain, string(urisMain),
		idSub, string(urisMain), idMain,
		idIDE, string(urisMain),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	tr := Transcript{}
	warnings, err := tr.Materialize(context.Background(), home, derivedDir)
	if err != nil {
		t.Fatalf("Materialize failed: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}

	// Subagent and IDE rows must not be materialized.
	if _, err := os.Stat(filepath.Join(derivedDir, idSub+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("subagent session should be excluded")
	}
	if _, err := os.Stat(filepath.Join(derivedDir, idIDE+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("IDE session should be excluded")
	}

	// Main session checks.
	mainDerived := filepath.Join(derivedDir, idMain+".jsonl")
	st, err := os.Stat(mainDerived)
	if err != nil {
		t.Fatalf("missing main derived file: %v", err)
	}
	info, inspectWarns, err := tr.Inspect(mainDerived, st.Size())
	if err != nil || len(inspectWarns) != 0 {
		t.Fatalf("Inspect(main) = %+v, %+v, %v", info, inspectWarns, err)
	}
	if info.ID != idMain || info.CWD != cwdMain || info.Title != "Main Title" {
		t.Fatalf("Inspect(main) = %+v, want id=%s cwd=%s title=Main Title", info, idMain, cwdMain)
	}

	// Cold-restored session (not in conversation_summaries.db) must still resolve CWD + heuristic title.
	coldDerived := filepath.Join(derivedDir, idCold+".jsonl")
	stCold, err := os.Stat(coldDerived)
	if err != nil {
		t.Fatalf("missing cold derived file: %v", err)
	}
	infoCold, _, err := tr.Inspect(coldDerived, stCold.Size())
	if err != nil {
		t.Fatalf("Inspect(cold) failed: %v", err)
	}
	if infoCold.ID != idCold || infoCold.CWD != cwdCold || infoCold.Title != "Cold restored prompt" {
		t.Fatalf("Inspect(cold) = %+v, want id=%s cwd=%s title='Cold restored prompt'", infoCold, idCold, cwdCold)
	}

	// Decode & TurnEnded & DeriveTurnState checks.
	raw, err := os.ReadFile(mainDerived)
	if err != nil {
		t.Fatal(err)
	}
	if state := tr.DeriveTurnState(raw); state != sessions.TurnIdle {
		t.Fatalf("DeriveTurnState = %q, want idle", state)
	}
	var allMsgs []sessions.Message
	var endedCount int
	for _, line := range splitNonEmptyLines(raw) {
		if TurnEnded(line) {
			endedCount++
		}
		msgs, warns := tr.Decode(line)
		if len(warns) != 0 {
			t.Fatalf("unexpected decode warnings: %+v", warns)
		}
		allMsgs = append(allMsgs, msgs...)
	}
	if endedCount != 1 {
		t.Fatalf("TurnEnded count = %d, want 1", endedCount)
	}
	if !TurnEnded([]byte(`{"kind":"record","record":{"step_index":2,"type":"PLANNER_RESPONSE","status":"ERROR","error":"boom"}}`)) {
		t.Fatal("TurnEnded should treat PLANNER_RESPONSE ERROR without tool_calls as ended")
	}
	if !TurnEnded([]byte(`{"kind":"record","record":{"step_index":3,"type":"ERROR_MESSAGE","status":"ERROR","error":"boom"}}`)) {
		t.Fatal("TurnEnded should treat ERROR_MESSAGE as ended")
	}
	if len(allMsgs) != 5 {
		t.Fatalf("decoded %d messages, want 5: %+v", len(allMsgs), allMsgs)
	}
	if allMsgs[0].Role != "user" || allMsgs[0].Text != "Fix the bug" {
		t.Fatalf("msg[0] = %+v, want stripped user prompt", allMsgs[0])
	}
	if allMsgs[1].Meta == nil || allMsgs[1].Meta.Kind != sessions.BlockToolCall || allMsgs[1].Meta.ToolName != "view_file" {
		t.Fatalf("msg[1] = %+v, want tool_call view_file", allMsgs[1])
	}
	if allMsgs[3].Meta == nil || allMsgs[3].Meta.Kind != sessions.BlockSystemNotice {
		t.Fatalf("msg[3] = %+v, want system notice for CHECKPOINT", allMsgs[3])
	}
	if allMsgs[4].Role != "assistant" || allMsgs[4].Text != "All fixed." {
		t.Fatalf("msg[4] = %+v, want final assistant text", allMsgs[4])
	}
}

func createTestConversationDB(t *testing.T, home, id, cwd string) {
	t.Helper()
	convsDir := filepath.Join(home, conversationsDir)
	if err := os.MkdirAll(convsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := nativeConversationDBPath(home, id)
	db, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE trajectory_meta (trajectory_id TEXT PRIMARY KEY, cascade_id TEXT, trajectory_type INTEGER, source INTEGER);
		CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER NOT NULL DEFAULT 0, status INTEGER NOT NULL DEFAULT 0, step_payload BLOB);
		CREATE TABLE trajectory_metadata_blob (id TEXT PRIMARY KEY, data BLOB);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO trajectory_meta VALUES ('traj-1', ?, 4, 17)`, id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO steps VALUES (0, 14, 3, X'080e')`)
	if err != nil {
		t.Fatal(err)
	}
	blob := buildTestTrajectoryMetadataBlob(pathToFileURI(cwd), id)
	_, err = db.Exec(`INSERT INTO trajectory_metadata_blob VALUES ('main', ?)`, blob)
	if err != nil {
		t.Fatal(err)
	}
}

func buildTestTrajectoryMetadataBlob(wsURI, id string) []byte {
	// Field 1 (nested msg with field 1 = wsURI), Field 6 = id, Field 7 = wsURI.
	sub := appendProtoBytesField(1, []byte(wsURI))
	var out []byte
	out = append(out, appendProtoBytesField(1, sub)...)
	out = append(out, appendProtoBytesField(6, []byte(id))...)
	out = append(out, appendProtoBytesField(7, []byte(wsURI))...)
	return out
}

func appendProtoBytesField(num uint64, val []byte) []byte {
	var b []byte
	b = binary.AppendUvarint(b, (num<<3)|2)
	b = binary.AppendUvarint(b, uint64(len(val)))
	return append(b, val...)
}

func writeTestNativeTranscript(t *testing.T, home, id string, lines []string) {
	t.Helper()
	p := nativeTranscriptPath(home, id)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	var content string
	for _, l := range lines {
		content += l + "\n"
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func splitNonEmptyLines(data []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, b := range data {
		if b == '\n' {
			if i > start {
				out = append(out, data[start:i])
			}
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, data[start:])
	}
	return out
}
