package livesync

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/redact"
)

func TestProjectionRedactsBeforeTruncationIncludingPartialPEM(t *testing.T) {
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + strings.Repeat("SENSITIVEKEYMATERIAL\n", 200) + "-----END OPENSSH PRIVATE KEY-----"
	partial := "--- a/key\n+++ b/key\n+-----BEGIN RSA PRIVATE KEY-----\n+SENSITIVEPREVIEWMATERIAL\n"
	messages := []sessions.Message{
		toolResultBlock("key-result", key+strings.Repeat("normal output\n", 100)),
		{Role: "tool", Text: "Write\n" + key, Meta: &sessions.StructuredMeta{Kind: sessions.BlockToolCall, CallID: "write-key", ToolName: "Write", Files: []sessions.DiffFileSummary{{Path: "key.pem", Preview: partial}}}},
	}
	out := compactForProjection(messages) // Production's decoder supplies raw messages.
	batch, err := PlanProjection(ProjectionState{SourceKey: "source"}, "head", 10, []SourceRecord{{Offset: 0, EndOffset: 10, RawHash: "hash", Messages: out}}, redact.Text)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := batch.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SENSITIVE") || strings.Contains(string(raw), "BEGIN ") {
		t.Fatalf("secret survived compaction: %s", raw)
	}
	if !strings.Contains(string(raw), "REDACTED:PRIVATE_KEY") {
		t.Fatal("missing redaction marker")
	}
	if !strings.Contains(messages[1].Meta.Files[0].Preview, "SENSITIVE") {
		t.Fatal("redaction mutated caller metadata")
	}
}

func TestProjectionRealAdapterPartialPrivateKeyPreview(t *testing.T) {
	key := "-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("SENSITIVEPREVIEWMATERIAL\n", 80) + "-----END RSA PRIVATE KEY-----"
	data, err := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "write-pem", "name": "Write", "input": map[string]string{"file_path": "key.pem", "content": key}}}}})
	if err != nil {
		t.Fatal(err)
	}
	messages, warnings := (claude.Transcript{}).Decode(data)
	if len(warnings) != 0 || len(messages) != 1 {
		t.Fatalf("decode: messages=%d warnings=%v", len(messages), warnings)
	}
	preview := messages[0].Meta.Files[0].Preview
	if !strings.Contains(preview, "SENSITIVE") || strings.Contains(preview, "END RSA") {
		t.Fatal("fixture must exercise adapter truncation inside a PEM block")
	}
	out := compactForProjection(messages)
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "SENSITIVE") || strings.Contains(string(raw), "BEGIN RSA") {
		t.Fatalf("adapter-clipped PEM leaked: %s", raw)
	}
}

func TestProjectionKeepsEveryParallelBlockUnderSerializedLimit(t *testing.T) {
	var input []sessions.Message
	for i := 0; i < 48; i++ {
		input = append(input, sessions.Message{Role: "tool", Text: strings.Repeat("arguments <>&\n", 200), Meta: &sessions.StructuredMeta{Kind: sessions.BlockToolCall, CallID: fmt.Sprintf("parallel-%d", i), ToolName: "Bash", Summary: "parallel command"}})
	}
	out := compactForProjection(input)
	if len(out) != len(input) {
		t.Fatalf("lost parallel calls: got %d want %d", len(out), len(input))
	}
	for i, m := range out {
		raw, _ := json.Marshal(m)
		if len(raw) > 2048 {
			t.Fatalf("block %d has %d wire bytes", i, len(raw))
		}
		if m.Meta.CallID != input[i].Meta.CallID || !m.Meta.BodyOmitted {
			t.Fatalf("missing identity/omission: %+v", m.Meta)
		}
	}
}

func TestProjectionMetadataSharesSerializedBudget(t *testing.T) {
	meta := &sessions.StructuredMeta{Kind: sessions.BlockToolCall, CallID: "large-meta", ToolName: "MultiEdit", BodyOmitted: true}
	for i := 0; i < 12; i++ {
		meta.Files = append(meta.Files, sessions.DiffFileSummary{Path: fmt.Sprintf("file-%d.go", i), Preview: strings.Repeat("+<escaped>&内容\n", 30), Additions: 30})
		meta.Plan = append(meta.Plan, sessions.PlanStep{Step: strings.Repeat("<step>&", 40), Status: "pending"})
		meta.Questions = append(meta.Questions, sessions.QuestionItem{Prompt: strings.Repeat("question", 40), Options: []string{strings.Repeat("<option>&", 60)}})
	}
	out := compactForProjection([]sessions.Message{{Role: "tool", Text: "large input", Meta: meta}})
	raw, _ := json.Marshal(out[0])
	if len(raw) > 2048 {
		t.Fatalf("metadata bypassed cap: %d", len(raw))
	}
	if !out[0].Meta.BodyOmitted || out[0].Meta.CallID != "large-meta" {
		t.Fatalf("lost omission/identity: %+v", out[0])
	}
	// Final/custom redaction may expand text, so planning must cap it again.
	record := SourceRecord{Offset: 0, EndOffset: 1, RawHash: "h", Messages: out}
	batch, err := PlanProjection(ProjectionState{SourceKey: "s"}, "h", 1, []SourceRecord{record}, func(s string) string { return strings.ReplaceAll(s, "input", strings.Repeat("x", 10000)) })
	if err != nil {
		t.Fatal(err)
	}
	final, _ := json.Marshal(batch.Records[0].Messages[0])
	if len(final) > 2048 {
		t.Fatalf("custom redactor exceeded cap: %d", len(final))
	}
}

func TestProjectionPreservesOmissionAndUTF8(t *testing.T) {
	input := toolResultBlock("unicode", strings.Repeat("中文🙂", 1000))
	input.Meta.BodyOmitted = true
	out := compactForProjection([]sessions.Message{input})
	if !out[0].Meta.BodyOmitted || !utf8.ValidString(out[0].Text) {
		t.Fatalf("invalid result: %+v", out[0])
	}
	short := toolResultBlock("already-omitted", "short")
	short.Meta.BodyOmitted = true
	if !compactForProjection([]sessions.Message{short})[0].Meta.BodyOmitted {
		t.Fatal("existing omission flag cleared")
	}
}
