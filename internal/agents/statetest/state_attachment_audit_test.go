package statetest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	agentstate "agentrepo/internal/agentstate"
)

// attachAuditAppend adds one native record line to an existing transcript.
func attachAuditAppend(t *testing.T, path, line string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// Codex record types that were never audited before this change. A local
// reference hidden in any of them must block the export before upload.
var attachAuditCodexTypes = []string{
	"event_msg", "compacted", "turn_context", "token_usage_record",
	"replacement_history", "user_instructions", "assistant_context",
}

func TestCodexExportBlocksLocalAttachmentHiddenInAnyAllowedRecord(t *testing.T) {
	refs := map[string]string{
		"local audio": `{"type":"local_audio","path":"/home/用户/录音.wav"}`,
		"file image":  `{"type":"input_image","image_url":"file:///E:/图片/a.png"}`,
	}
	for _, typ := range attachAuditCodexTypes {
		for refName, ref := range refs {
			t.Run(typ+"/"+refName, func(t *testing.T) {
				s, _ := codexFixture(t)
				attachAuditAppend(t, s.File, `{"type":"`+typ+`","payload":{"items":[{"nested":[`+ref+`]}]}}`)
				cas := newFakeCAS(t)
				result, err := testStateEngine().Export(context.Background(), s, cas.upload)
				if !errors.Is(err, codex.ErrCodexDependency) {
					t.Fatalf("err = %v, want ErrCodexDependency", err)
				}
				if len(cas.uploads) != 0 || result.ManifestSHA256 != "" {
					t.Fatalf("blocked session uploaded %v, manifest %q", cas.uploads, result.ManifestSHA256)
				}
			})
		}
	}
}

func TestCodexExportKeepsPathProseAndRemoteImagesExportable(t *testing.T) {
	s, _ := codexFixture(t)
	attachAuditAppend(t, s.File, `{"type":"event_msg","payload":{"type":"user_message","message":"open E:\\图片\\a.png or /home/用户/a.png"}}`)
	attachAuditAppend(t, s.File, `{"type":"response_item","payload":{"type":"message","content":[{"type":"input_image","image_url":"https://example.com/a.png"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="}]}}`)
	cas := newFakeCAS(t)
	result, err := testStateEngine().Export(context.Background(), s, cas.upload)
	if err != nil {
		t.Fatalf("export blocked a non-reference record: %v", err)
	}
	if result.ManifestSHA256 == "" || len(cas.uploads) == 0 {
		t.Fatalf("export produced no manifest: %+v uploads=%v", result, cas.uploads)
	}
}

func TestClaudeExportBlocksLocalAttachmentBeforeUpload(t *testing.T) {
	fixture := newClaudeFixture(t)
	attachAuditAppend(t, fixture.mainPath,
		`{"type":"user","sessionId":"`+testSessionID+`","cwd":"E:\\project\\AgentRepo","version":"2.1.316","message":{"role":"user","content":[{"type":"image","source":{"type":"file","path":"E:\\图片\\截图.png"}}]}}`)
	cas := newFakeCAS(t)
	result, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload)
	if !errors.Is(err, claude.ErrClaudeDependency) {
		t.Fatalf("err = %v, want ErrClaudeDependency", err)
	}
	if len(cas.uploads) != 0 || result.ManifestSHA256 != "" {
		t.Fatalf("blocked session uploaded %v, manifest %q", cas.uploads, result.ManifestSHA256)
	}
}

func TestClaudeExportBlocksLocalAttachmentInSubagentTranscriptBeforeUpload(t *testing.T) {
	fixture := newClaudeFixture(t)
	subagent := filepath.Join(fixture.sessionDir, "subagents", "agent-abc.jsonl")
	writeTestFile(t, subagent,
		`{"type":"user","sessionId":"`+testSessionID+`","cwd":"E:\\project\\AgentRepo","version":"2.1.316","message":{"role":"user","content":[{"type":"document","filePath":"/home/用户/a.pdf"}]}}`+"\n")
	cas := newFakeCAS(t)
	if _, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload); !errors.Is(err, claude.ErrClaudeDependency) {
		t.Fatalf("err = %v, want ErrClaudeDependency", err)
	}
	if len(cas.uploads) != 0 {
		t.Fatalf("blocked session uploaded %v", cas.uploads)
	}
}

func TestClaudeExportKeepsInlineAttachmentsAndPathProseExportable(t *testing.T) {
	fixture := newClaudeFixture(t)
	attachAuditAppend(t, fixture.mainPath,
		`{"type":"user","sessionId":"`+testSessionID+`","cwd":"E:\\project\\AgentRepo","version":"2.1.316","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},{"type":"text","text":"open E:\\图片\\a.png"}]}}`)
	cas := newFakeCAS(t)
	result, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatalf("inline attachment or prose path blocked: %v", err)
	}
	if result.ManifestSHA256 == "" || !slices.Contains(cas.uploads, agentstate.KindTranscript) {
		t.Fatalf("export incomplete: manifest %q uploads %v", result.ManifestSHA256, cas.uploads)
	}
}
