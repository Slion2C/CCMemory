package claude

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentstate "agentrepo/internal/agentstate"
)

const attachmentSessionID = "0b9f1c2e-1111-4222-8333-444455556666"

const attachmentCWD = `E:\项目\AgentRepo`

func attachmentLine(content string) string {
	return `{"type":"user","sessionId":"` + attachmentSessionID + `","cwd":"E:\\项目\\AgentRepo","version":"2.1.316","message":{"role":"user","content":` + content + `}}`
}

func TestClaudeAttachmentShapeClassification(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		blocked bool
	}{
		{"file source with path", `[{"type":"image","source":{"type":"file","path":"E:\\图片\\截图.png"}}]`, true},
		{"file source with file_id only", `[{"type":"image","source":{"type":"file","file_id":"file-1"}}]`, true},
		{"path member on block", `[{"type":"image","filePath":"/home/用户/a.png"}]`, true},
		{"path member on source", `[{"type":"document","source":{"type":"base64","path":"/x.pdf"}}]`, true},
		{"non-object source", `[{"type":"image","source":"E:\\图片\\a.png"}]`, true},
		{"unknown source type", `[{"type":"audio","source":{"type":"s3","url":"s3://bucket/a"}}]`, true},
		{"file url in url source", `[{"type":"document","source":{"type":"url","url":"file:///E:/a.pdf"}}]`, true},
		{"nested tool result image file", `[{"type":"tool_result","content":[{"type":"image","source":{"type":"file","path":"/x.png"}}]}]`, true},
		{"escaped source key still detected", `[{"type":"image","\u0073ource":{"type":"file","path":"/x.png"}}]`, true},
		{"inline base64 image", `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]`, false},
		{"inline base64 audio", `[{"type":"audio","source":{"type":"base64","media_type":"audio/wav","data":"UklGRg=="}}]`, false},
		{"inline text document", `[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"hi"}}]`, false},
		{"remote https url", `[{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf"}}]`, false},
		{"plain text mentions path", `"see E:\\项目\\a.png and /home/用户/a.png"`, false},
		{"tool result text mentions path", `[{"type":"tool_result","content":[{"type":"text","text":"wrote C:\\a\\b.png"}]}]`, false},
		{"bare typed object without source or path", `[{"type":"image"}]`, false},
		{"non-attachment object with path", `[{"type":"tool_result","path":"/x.png"}]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hasClaudeLocalAttachment([]byte(attachmentLine(tc.payload)))
			if got != tc.blocked {
				t.Fatalf("blocked = %v, want %v", got, tc.blocked)
			}
		})
	}
}

func TestClaudeAttachmentMalformedLineIsNotInspected(t *testing.T) {
	// Malformed lines keep the existing malformed-line policy: the scan counts
	// them and the bytes are copied. The audit makes no claim about them.
	if hasClaudeLocalAttachment([]byte(`{"type":"user","message":{"content":[{"type":"image","source":{"type":"file","path":"/x.png"`)) {
		t.Fatal("malformed line must not be classified by the audit")
	}
}

func TestClaudeRewriteBlocksLocalAttachmentBeforeRewriting(t *testing.T) {
	input := attachmentLine(`[{"type":"image","source":{"type":"file","path":"E:\\图片\\a.png"}}]`) + "\n"
	var out bytes.Buffer
	stats, err := RewriteTranscript(context.Background(), strings.NewReader(input), &out, agentstate.RewriteOptions{
		SourceCWD: attachmentCWD,
		SourceOS:  "windows",
		TargetCWD: "/home/lin/repo",
	})
	if !errors.Is(err, ErrClaudeDependency) {
		t.Fatalf("err = %v, want ErrClaudeDependency", err)
	}
	if stats.Rewritten != 0 || strings.Contains(out.String(), "/home/lin/repo") {
		t.Fatalf("blocked record was rewritten: stats=%+v out=%q", stats, out.String())
	}
}

func TestClaudeRewriteAllowsInlineAttachmentsAndPathProse(t *testing.T) {
	input := attachmentLine(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},{"type":"text","text":"open E:\\图片\\a.png"}]`) + "\n"
	want := strings.Replace(input, `"cwd":"E:\\项目\\AgentRepo"`, `"cwd":"/home/lin/repo"`, 1)
	var out bytes.Buffer
	stats, err := RewriteTranscript(context.Background(), strings.NewReader(input), &out, agentstate.RewriteOptions{
		SourceCWD: attachmentCWD,
		SourceOS:  "windows",
		TargetCWD: "/home/lin/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != want || stats.Rewritten != 1 {
		t.Fatalf("out = %q, stats = %+v", out.String(), stats)
	}
}

// claudeSessionLayout writes a main transcript and optional subagent transcript
// under a temporary Claude home and returns the matching layout.
func claudeSessionLayout(t *testing.T, mainLine, subagentLine string) agentstate.Layout {
	t.Helper()
	home := t.TempDir()
	project := EncodeProjectDir(attachmentCWD)
	projectDir := filepath.Join(home, "projects", project)
	sessionDir := filepath.Join(projectDir, attachmentSessionID)
	mainPath := filepath.Join(projectDir, attachmentSessionID+".jsonl")
	if err := os.MkdirAll(filepath.Join(sessionDir, "subagents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte(mainLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if subagentLine != "" {
		if err := os.WriteFile(filepath.Join(sessionDir, "subagents", "agent-a.jsonl"), []byte(subagentLine+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return agentstate.Layout{
		Home:       home,
		MainFile:   mainPath,
		SessionID:  attachmentSessionID,
		ProjectDir: project,
		SessionDir: sessionDir,
	}
}

func cleanScans() map[string]agentstate.Scan {
	return map[string]agentstate.Scan{"main": {CWDs: map[string]int{attachmentCWD: 1}}}
}

func TestClaudeSourceCWDBlocksMainAndSubagentReferences(t *testing.T) {
	ref := attachmentLine(`[{"type":"image","source":{"type":"file","path":"E:\\图片\\a.png"}}]`)
	clean := attachmentLine(`[{"type":"text","text":"ok"}]`)

	t.Run("main transcript", func(t *testing.T) {
		layout := claudeSessionLayout(t, ref, "")
		if _, err := (State{}).SourceCWD(cleanScans(), layout, "windows"); !errors.Is(err, ErrClaudeDependency) {
			t.Fatalf("err = %v, want ErrClaudeDependency", err)
		}
	})
	t.Run("subagent transcript", func(t *testing.T) {
		layout := claudeSessionLayout(t, clean, ref)
		if _, err := (State{}).SourceCWD(cleanScans(), layout, "windows"); !errors.Is(err, ErrClaudeDependency) {
			t.Fatalf("err = %v, want ErrClaudeDependency", err)
		}
	})
	t.Run("clean session still resolves its cwd", func(t *testing.T) {
		layout := claudeSessionLayout(t, clean, clean)
		got, err := (State{}).SourceCWD(cleanScans(), layout, "windows")
		if err != nil || got != attachmentCWD {
			t.Fatalf("SourceCWD = %q, %v", got, err)
		}
	})
}

func TestClaudeAttachmentErrorsDoNotLeakPaths(t *testing.T) {
	ref := attachmentLine(`[{"type":"image","filePath":"E:\\图片\\私密\\a.png"}]`)
	layout := claudeSessionLayout(t, ref, "")
	_, err := (State{}).SourceCWD(cleanScans(), layout, "windows")
	if !errors.Is(err, ErrClaudeDependency) {
		t.Fatalf("err = %v", err)
	}
	for _, leak := range []string{"私密", "图片", "E:\\", layout.MainFile, layout.Home} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error %q leaks %q", err, leak)
		}
	}
}
