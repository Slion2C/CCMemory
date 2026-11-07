package codex

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	agentstate "agentrepo/internal/agentstate"
)

const auditSessionID = "0b9f1c2e-1111-4222-8333-444455556666"

// auditCWD carries Unicode so every test also exercises a non-ASCII cwd.
const auditCWD = "/home/用户/项目"

func auditMeta(id string) string {
	return `{"timestamp":"2026-11-01T04:00:00Z","type":"session_meta","payload":{"id":"` + id +
		`","cwd":"` + auditCWD + `","cli_version":"0.166.0","originator":"codex_cli_rs","source":"cli"}}`
}

// auditRecord wraps nested in a payload that also carries cwd, so turn_context
// records reach their cwd check whether or not they contain a reference.
func auditRecord(typ, nested string) string {
	return `{"timestamp":"2026-11-01T04:00:01Z","type":"` + typ + `","payload":{"cwd":"` + auditCWD +
		`","nested":` + nested + `}}`
}

func auditRollout(records ...string) string {
	lines := append([]string{auditMeta(auditSessionID)}, records...)
	return strings.Join(lines, "\n") + "\n"
}

// auditProcess runs the same pass that Export (SourceCWD) and restore use.
// With no TargetCWD the pass writes every line unchanged, which lets the tests
// assert byte-exact output.
func auditProcess(t *testing.T, data string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	_, _, err := processCodexRollout(context.Background(), &out, strings.NewReader(data), agentstate.RewriteOptions{
		SessionID: auditSessionID,
		SourceOS:  "linux",
	})
	return out.String(), err
}

// Every shape below is a typed local reference. Each is blocked wherever it
// appears in an allowed record.
var auditLocalRefs = map[string]string{
	"local_image_unicode_windows": `{"type":"local_image","path":"E:\\图片\\截图 1.png"}`,
	"local_audio_posix":           `{"type":"local_audio","path":"/home/用户/录音.wav"}`,
	"local_image_malformed_path":  `{"type":"local_image","path":42}`,
	"input_image_file_url":        `{"type":"input_image","image_url":"file:///E:/图片/a.png"}`,
	"input_image_windows_path":    `{"type":"input_image","image_url":"C:\\Users\\用户\\a.png"}`,
	"input_image_object_url":      `{"type":"input_image","image_url":{"url":"https://example.com/a.png"}}`,
	"input_image_number_url":      `{"type":"input_image","image_url":42}`,
	"input_image_missing_url":     `{"type":"input_image","file_id":"file-1"}`,
	"input_image_empty_url":       `{"type":"input_image","image_url":""}`,
}

// Remote and inline image URLs keep their existing policy: copied, never fetched.
var auditAllowedRefs = map[string]string{
	"input_image_data_url": `{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="}`,
	"input_image_https":    `{"type":"input_image","image_url":"https://example.com/a.png"}`,
	"input_image_http":     `{"type":"input_image","image_url":"http://example.com/a.png"}`,
}

// auditNestings places one object at increasing depth inside the payload.
var auditNestings = map[string]func(string) string{
	"depth1_array":   func(ref string) string { return `{"items":[` + ref + `]}` },
	"depth2_objects": func(ref string) string { return `{"outer":{"inner":[{"deep":` + ref + `}]}}` },
	"depth4_mixed": func(ref string) string {
		return `{"a":[{"b":[[{"c":{"d":[` + ref + `]}}]]}]}`
	}, // a list of lists sitting inside objects
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestCodexAuditBlocksLocalRefsInEveryAllowedRecordType(t *testing.T) {
	for _, typ := range sortedKeys(codexStateRecordTypes) {
		if typ == "session_meta" {
			continue // a second session_meta is a separate, blocked case
		}
		for _, nesting := range sortedKeys(auditNestings) {
			for _, refName := range sortedKeys(auditLocalRefs) {
				name := typ + "/" + nesting + "/" + refName
				t.Run(name, func(t *testing.T) {
					data := auditRollout(auditRecord(typ, auditNestings[nesting](auditLocalRefs[refName])))
					out, err := auditProcess(t, data)
					if !errors.Is(err, ErrCodexDependency) {
						t.Fatalf("err = %v, want ErrCodexDependency", err)
					}
					if strings.Contains(out, auditLocalRefs[refName]) {
						t.Fatal("blocked record reached the output")
					}
				})
			}
		}
	}
}

func TestCodexAuditBlocksLocalRefInSessionMetaPayload(t *testing.T) {
	meta := `{"timestamp":"2026-11-01T04:00:00Z","type":"session_meta","payload":{"id":"` + auditSessionID +
		`","cwd":"` + auditCWD + `","cli_version":"0.166.0","originator":"codex_cli_rs","source":"cli",` +
		`"base_instructions":{"attachments":[` + auditLocalRefs["local_image_unicode_windows"] + `]}}}`
	if _, err := auditProcess(t, meta+"\n"); !errors.Is(err, ErrCodexDependency) {
		t.Fatalf("session_meta err = %v, want ErrCodexDependency", err)
	}
}

func TestCodexAuditAllowsRemoteAndDataURLsUnchangedWithoutFetching(t *testing.T) {
	for _, typ := range sortedKeys(codexStateRecordTypes) {
		if typ == "session_meta" {
			continue
		}
		for _, refName := range sortedKeys(auditAllowedRefs) {
			t.Run(typ+"/"+refName, func(t *testing.T) {
				data := auditRollout(auditRecord(typ, auditNestings["depth2_objects"](auditAllowedRefs[refName])))
				out, err := auditProcess(t, data)
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if out != data {
					t.Fatalf("output changed:\n got %q\nwant %q", out, data)
				}
			})
		}
	}
}

func TestCodexAuditIgnoresPathsInOrdinaryText(t *testing.T) {
	// The path appears only as prose or as an escaped JSON string. Neither
	// is a typed reference, so the record must pass untouched.
	prose := `{"type":"input_text","text":"see E:\\图片\\a.png and /home/用户/a.png"}`
	escaped := `{"type":"input_text","text":"{\"type\":\"local_image\",\"path\":\"/x.png\"}"}`
	for _, record := range []string{prose, escaped} {
		data := auditRollout(`{"timestamp":"2026-11-01T04:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[` + record + `]}}`)
		out, err := auditProcess(t, data)
		if err != nil || out != data {
			t.Fatalf("prose path blocked or altered: err=%v out=%q", err, out)
		}
	}
}

func TestCodexAuditTreatsMalformedJSONAsIncomplete(t *testing.T) {
	data := auditRollout(`{"type":"event_msg","payload":{"nested":[{"type":"local_image","path":"/x.png"}`)
	if _, err := auditProcess(t, data); !errors.Is(err, agentstate.ErrIncompleteTranscript) {
		t.Fatalf("err = %v, want ErrIncompleteTranscript", err)
	}
}

func TestCodexAuditRunsBeforeRestoreRewrite(t *testing.T) {
	// A turn_context that carries a reference must fail during restore too,
	// before its cwd is rewritten.
	data := auditRollout(auditRecord("turn_context", `{"x":[`+auditLocalRefs["input_image_file_url"]+`]}`))
	var out bytes.Buffer
	_, err := (State{}).Rewrite(context.Background(), &out, strings.NewReader(data), agentstate.RewriteOptions{
		SessionID: auditSessionID,
		SourceCWD: auditCWD,
		SourceOS:  "linux",
		TargetCWD: "/srv/restored",
	})
	if !errors.Is(err, ErrCodexDependency) {
		t.Fatalf("restore err = %v, want ErrCodexDependency", err)
	}
	// The session_meta line before the blocked record may already be rewritten.
	// The blocked turn_context must never reach the output.
	if strings.Contains(out.String(), `"type":"turn_context"`) {
		t.Fatal("blocked turn_context was written during restore")
	}
}

func TestCodexAuditErrorsDoNotLeakPaths(t *testing.T) {
	data := auditRollout(auditRecord("event_msg", `{"x":`+auditLocalRefs["local_image_unicode_windows"]+`}`))
	_, err := auditProcess(t, data)
	if err == nil {
		t.Fatal("expected a block")
	}
	for _, leak := range []string{"截图", "E:\\", "图片"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error %q leaks %q", err, leak)
		}
	}
}

func TestHasCodexLocalAttachmentShapes(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		{"local image top level", `{"type":"local_image","path":"/a.png"}`, true},
		{"nested local audio", `{"a":[{"b":{"type":"local_audio"}}]}`, true},
		{"input image data", `{"type":"input_image","image_url":"data:image/png;base64,AAAA"}`, false},
		{"input image https", `{"type":"input_image","image_url":"https://x.test/a.png"}`, false},
		{"input image file", `{"type":"input_image","image_url":"file:///a.png"}`, true},
		{"input image missing url", `{"type":"input_image"}`, true},
		{"text mentions local image", `{"type":"input_text","text":"local_image /a.png"}`, false},
		{"malformed json fails closed", `{"type":`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasCodexLocalAttachment([]byte(tc.data)); got != tc.want {
				t.Fatalf("hasCodexLocalAttachment = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCodexAuditKeepsUnknownRecordTypesBlocked(t *testing.T) {
	data := auditRollout(`{"type":"future_history","payload":{"items":[]}}`)
	if _, err := auditProcess(t, data); !errors.Is(err, ErrCodexDependency) {
		t.Fatalf("err = %v, want ErrCodexDependency", err)
	}
}
