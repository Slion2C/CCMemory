package statetest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	transcript "agentrepo/internal/agents/internal/transcript"
	sessions "agentrepo/internal/sessions"
)

// TestWarningTaxonomyIsStable pins the machine-readable kinds and the Chinese
// words users see, so scanning and history can share one vocabulary.
func TestWarningTaxonomyIsStable(t *testing.T) {
	const uuid = "33333333-3333-4333-8333-333333333333"
	cases := []struct {
		name string
		w    sessions.Warning
		kind sessions.WarningKind
		want string
	}{
		{name: "corrupt", w: sessions.NewCorruptWarning(), kind: sessions.Corrupt, want: "损坏"},
		{name: "truncated", w: sessions.NewTruncatedWarning(), kind: sessions.Truncated, want: "截断"},
		{name: "unsupported", w: sessions.NewUnsupportedWarning(`记录类型 "future-event"`), kind: sessions.Unsupported, want: "暂不支持"},
		{name: "oversized", w: sessions.NewOversizedWarning("2 MiB"), kind: sessions.Oversized, want: "2 MiB"},
		{name: "invalid id", w: sessions.NewInvalidIDWarning("not-a-uuid"), kind: sessions.InvalidID, want: "UUID"},
		{name: "unsupported agent", w: sessions.NewUnsupportedAgentWarning("unknown"), kind: sessions.UnsupportedAgent, want: "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.w.Kind != c.kind {
				t.Fatalf("kind = %q, want %q", c.w.Kind, c.kind)
			}
			if !strings.Contains(c.w.Detail, c.want) {
				t.Fatalf("detail %q does not contain %q", c.w.Detail, c.want)
			}
			if c.w.String() != c.w.Detail {
				t.Fatalf("String() must return the stable message")
			}
		})
	}

	valid := []string{
		uuid,
		"12345678-1234-4234-8234-123456789abc",
		"AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE",
	}
	for _, id := range valid {
		if !sessions.ValidSessionID(id) {
			t.Errorf("ValidSessionID(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"", "not-a-uuid", uuid + "x", strings.ReplaceAll(uuid, "-", ""), "1234"} {
		if sessions.ValidSessionID(id) {
			t.Errorf("ValidSessionID(%q) = true, want false", id)
		}
	}
}

// TestAggregatorKeepsWarningsBounded proves that many records with the same or
// different record types still produce a handful of per-file warnings.
func TestAggregatorKeepsWarningsBounded(t *testing.T) {
	agg := sessions.NewAggregator()
	for line := 1; line <= 40; line++ {
		agg.Add(sessions.NewCorruptWarning(), line)
		agg.Add(sessions.NewUnsupportedWarning(fmt.Sprintf(`记录类型 "future-%02d"`, line%7)), line)
	}
	agg.Add(sessions.NewOversizedWarning("2 MiB"), 0)
	summaries := agg.Summaries(func(n int) string { return fmt.Sprintf("第 %d 行", n) })
	if len(summaries) != 3 {
		t.Fatalf("want one summary per kind, got %+v", summaries)
	}
	unsupported, corrupt, oversized := summaries[0], summaries[1], summaries[2]
	if unsupported.Kind != sessions.Unsupported || !strings.Contains(unsupported.Detail, "future-01") ||
		!strings.Contains(unsupported.Detail, "共 40 条") ||
		!strings.Contains(unsupported.Detail, "等 7 种") {
		t.Fatalf("unexpected unsupported summary: %+v", unsupported)
	}
	if corrupt.Kind != sessions.Corrupt || !strings.Contains(corrupt.Detail, "第 1 行") ||
		!strings.Contains(corrupt.Detail, "共 40 条") {
		t.Fatalf("unexpected corrupt summary: %+v", corrupt)
	}
	if oversized.Kind != sessions.Oversized || !strings.Contains(oversized.Detail, "2 MiB") {
		t.Fatalf("unexpected oversized summary: %+v", oversized)
	}
	// The summary keeps the first location and at most a handful of subjects
	// instead of repeating one sentence per record.
	if strings.Count(unsupported.Detail, "future-") > 5 {
		t.Fatalf("warning was not aggregated: %q", unsupported.Detail)
	}
}

// TestCodexKnownRecordTypesDoNotWarn is the format-seam regression test for the
// known-type table: every type current Codex versions write is recognised, and
// a genuinely unknown one still warns.
func TestCodexKnownRecordTypesDoNotWarn(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	dir := t.TempDir()
	var b strings.Builder
	for _, line := range []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": `D:\work`}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": "开场"}},
	} {
		b.Write(record(t, line))
		b.WriteByte('\n')
	}
	for typ := range codex.CodexRecordTypes {
		if typ == "session_meta" || typ == "response_item" {
			continue
		}
		b.Write(record(t, map[string]any{"type": typ, "payload": map[string]any{}}))
		b.WriteByte('\n')
	}
	path := filepath.Join(dir, "known.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	info, warnings, err := mustAdapter(t, "codex").Inspect(path, int64(b.Len()))
	if err != nil {
		t.Fatalf("inspect known types: %v", err)
	}
	if info.ID != id || info.Title != "开场" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if len(warnings) != 0 {
		t.Fatalf("known Codex record types must not warn, got %+v", warnings)
	}

	// The same seam must still report a truly unknown record type.
	_, warnings = mustAdapter(t, "codex").Decode(record(t, map[string]any{"type": "future-record"}))
	if len(warnings) != 1 || warnings[0].Kind != sessions.Unsupported {
		t.Fatalf("unknown Codex record type must warn, got %+v", warnings)
	}
}

// TestClaudeKnownRecordTypesDoNotWarn mirrors the Codex test for the Claude
// table, including the isSidechain flag that marks sub-agent turns.
func TestClaudeKnownRecordTypesDoNotWarn(t *testing.T) {
	const id = "33333333-3333-4333-8333-333333333333"
	dir := t.TempDir()
	var b strings.Builder
	lines := []any{
		map[string]any{
			"type": "user", "sessionId": id, "cwd": `D:\work`, "isSidechain": false,
			"message": map[string]any{"role": "user", "content": "开场"},
		},
		// A sidechain turn is a known shape and never surfaces as a session.
		map[string]any{
			"type": "user", "sessionId": id, "cwd": `D:\work`, "isSidechain": true,
			"message": map[string]any{"role": "user", "content": "子代理"},
		},
	}
	for _, line := range lines {
		b.Write(record(t, line))
		b.WriteByte('\n')
	}
	for typ := range claude.ClaudeRecordTypes {
		if typ == "user" || typ == "assistant" {
			continue
		}
		b.Write(record(t, map[string]any{"type": typ, "sessionId": id, "cwd": `D:\work`}))
		b.WriteByte('\n')
	}
	path := filepath.Join(dir, "known.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	info, warnings, err := mustAdapter(t, "claude").Inspect(path, int64(b.Len()))
	if err != nil {
		t.Fatalf("inspect known types: %v", err)
	}
	if info.ID != id || info.Title != "开场" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if len(warnings) != 0 {
		t.Fatalf("known Claude record types must not warn, got %+v", warnings)
	}

	_, warnings = mustAdapter(t, "claude").Decode(record(t, map[string]any{"type": "future-event"}))
	if len(warnings) != 1 || warnings[0].Kind != sessions.Unsupported {
		t.Fatalf("unknown Claude record type must warn, got %+v", warnings)
	}
}

// TestInspectClassifiesTruncatedLines distinguishes a torn in-progress write
// from a record that is genuinely malformed.
func TestInspectClassifiesTruncatedLines(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	dir := t.TempDir()
	meta := string(record(t, map[string]any{
		"type": "session_meta", "payload": map[string]any{"id": id, "cwd": `D:\work`},
	}))

	// A newline-terminated but incomplete JSON object is a truncated record;
	// the valid record after it must still be inspected.
	path := filepath.Join(dir, "truncated.jsonl")
	content := meta + "\n" + `{"type":"response_item","payload":` + "\n" +
		string(record(t, map[string]any{"type": "response_item", "payload": map[string]any{
			"type": "message", "role": "user", "content": "仍然可读",
		}})) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	info, warnings, err := mustAdapter(t, "codex").Inspect(path, int64(len(content)))
	if err != nil {
		t.Fatalf("truncated record must not fail inspection: %v", err)
	}
	if info.ID != id || info.Title != "仍然可读" {
		t.Fatalf("readable records around the truncated line were lost: %+v", info)
	}
	if len(warnings) != 1 || warnings[0].Kind != sessions.Truncated || !strings.Contains(warnings[0].Detail, "截断") {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}

	// A final unterminated incomplete record is an in-progress native write and
	// is intentionally silent.
	inProgress := filepath.Join(dir, "in-progress.jsonl")
	content = meta + "\n" + `{"type":"response_item","payload":{"type":"message"`
	if err := os.WriteFile(inProgress, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	_, warnings, err = mustAdapter(t, "codex").Inspect(inProgress, int64(len(content)))
	if err != nil {
		t.Fatalf("in-progress tail must not fail inspection: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("an in-progress final line must be silent, got %+v", warnings)
	}

	// A terminated line that is not JSON at all stays corrupt.
	corrupt := filepath.Join(dir, "corrupt.jsonl")
	content = meta + "\nnot json at all\n"
	if err := os.WriteFile(corrupt, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	_, warnings, err = mustAdapter(t, "codex").Inspect(corrupt, int64(len(content)))
	if err != nil {
		t.Fatalf("corrupt record must not fail inspection: %v", err)
	}
	if len(warnings) != 1 || warnings[0].Kind != sessions.Corrupt {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
}

// TestInspectReportsOversizedFirstRecord covers the pathological file whose
// first record is larger than the inspection window: the identity is
// unreachable, so the real cause is an oversized record, not a corrupt one.
func TestInspectReportsOversizedFirstRecord(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	path := filepath.Join(t.TempDir(), "oversized-first.jsonl")
	content := `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"D:\\work","padding":"` +
		strings.Repeat("x", transcript.InspectWindow+1024) + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	_, warnings, err := mustAdapter(t, "codex").Inspect(path, int64(len(content)))
	if !errors.Is(err, sessions.ErrMissingSessionID) {
		t.Fatalf("want ErrMissingSessionID, got %v", err)
	}
	if len(warnings) != 1 || warnings[0].Kind != sessions.Oversized || !strings.Contains(warnings[0].Detail, "256 KiB") {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}
}
