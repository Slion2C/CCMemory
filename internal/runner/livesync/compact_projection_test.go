package livesync

import (
	"encoding/json"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
)

func toolResultBlock(callID string, body string) sessions.Message {
	return sessions.Message{
		Role: "tool",
		Text: body,
		Meta: &sessions.StructuredMeta{Kind: sessions.BlockToolResult, CallID: callID},
	}
}

func TestCompactProjectionBoundsToolResult(t *testing.T) {
	body := strings.Repeat("x", 200<<10)
	blocks := compactForProjection([]sessions.Message{toolResultBlock("call_1", body)})
	if len(blocks) != 1 {
		t.Fatalf("blocks = %d", len(blocks))
	}
	if len(blocks[0].Text) > projectionResultBytes+8 {
		t.Fatalf("result text is %d bytes", len(blocks[0].Text))
	}
	if !blocks[0].Meta.BodyOmitted {
		t.Fatal("a 200 KiB body must be flagged as omitted")
	}
	if blocks[0].Meta.CallID != "call_1" || blocks[0].Kind != "tool_result" {
		t.Fatalf("unexpected block: %+v", blocks[0])
	}
}

func TestCompactProjectionKeepsLegacyToolTextOut(t *testing.T) {
	blocks := compactForProjection([]sessions.Message{{Role: "tool", Text: "TOOL-STDOUT-SECRET"}})
	if len(blocks) != 0 {
		t.Fatalf("unstructured tool text leaked into the projection: %+v", blocks)
	}
}

func TestCompactProjectionBoundsDiffPreview(t *testing.T) {
	var preview []string
	for i := 0; i < 200; i++ {
		preview = append(preview, "+line")
	}
	blocks := compactForProjection([]sessions.Message{{
		Role: "tool",
		Text: "Edit\n" + strings.Repeat("y", 50<<10),
		Meta: &sessions.StructuredMeta{
			Kind:     sessions.BlockToolCall,
			CallID:   "call_edit",
			ToolName: "Edit",
			Summary:  strings.Repeat("s", 4096),
			Files: []sessions.DiffFileSummary{{
				Path: "a.go", Additions: 200, Preview: strings.Join(preview, "\n"),
			}},
		},
	}})
	if len(blocks) != 1 {
		t.Fatalf("blocks = %d", len(blocks))
	}
	if lines := strings.Split(blocks[0].Meta.Files[0].Preview, "\n"); len(lines) > projectionPreviewLines {
		t.Fatalf("preview kept %d lines", len(lines))
	}
	if len(blocks[0].Text) > projectionTextBytes+8 {
		t.Fatalf("call text is %d bytes", len(blocks[0].Text))
	}
	if len(blocks[0].Meta.Summary) > projectionSummaryBytes+8 {
		t.Fatalf("summary is %d bytes", len(blocks[0].Meta.Summary))
	}
}

// TestProjectionEnvelopeStaysContractChecked pins the invariants the Hub relies
// on: a GUI-enriched envelope is still a bounded, non-canonical, non-recoverable
// history projection.
func TestProjectionEnvelopeStaysContractChecked(t *testing.T) {
	record := SourceRecord{
		Offset: 0, EndOffset: 1000, RawHash: "abc",
		Messages: compactForProjection([]sessions.Message{toolResultBlock("call_1", strings.Repeat("z", 200<<10))}),
	}
	batch, err := PlanProjection(ProjectionState{SourceKey: "src"}, "head", 1000, []SourceRecord{record}, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := batch.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 4<<10 {
		t.Fatalf("envelope grew to %d bytes", len(raw))
	}
	if batch.Canonical || batch.Recoverable || batch.Mode != ProjectionMode || batch.Schema != ProjectionSchema {
		t.Fatalf("projection contract changed: %+v", batch)
	}
	var decoded ProjectionBatch
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Records[0].Messages[0].Meta == nil || !decoded.Records[0].Messages[0].Meta.BodyOmitted {
		t.Fatalf("omission flag did not survive the wire: %+v", decoded.Records[0].Messages[0])
	}
}

func TestProjectionRedactsStructuredMetadata(t *testing.T) {
	record := SourceRecord{
		Offset: 0, EndOffset: 10, RawHash: "abc",
		Messages: []sessions.SyncedMessage{{
			Role: "tool", Kind: "block",
			Meta: &sessions.StructuredMeta{
				Kind:    sessions.BlockToolCall,
				Summary: "export API_KEY=sk-ant-abcdefghijklmnopqrstuvwxyz012345",
			},
		}},
	}
	batch, err := PlanProjection(ProjectionState{SourceKey: "src"}, "head", 10, []SourceRecord{record},
		func(value string) string {
			return strings.ReplaceAll(value, "sk-ant-abcdefghijklmnopqrstuvwxyz012345", "[REDACTED]")
		})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := batch.Marshal()
	if strings.Contains(string(raw), "sk-ant-") {
		t.Fatalf("structured metadata leaked: %s", raw)
	}
}
