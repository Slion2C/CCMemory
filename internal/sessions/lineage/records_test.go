package lineage

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/redact"
)

// metaAdapter decodes every credential-bearing display field the canonical
// record carries: Text, Summary, Files[].Preview, Plan and Questions. The native
// envelope deliberately mirrors the shape Claude/Codex adapters emit.
type metaAdapter struct{}

func (metaAdapter) Name() string                    { return "meta-test" }
func (metaAdapter) RootDir(home string) string      { return home }
func (metaAdapter) Match(string) bool               { return false }
func (metaAdapter) Titles(string) map[string]string { return nil }
func (metaAdapter) Inspect(string, int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	return sessions.TranscriptInfo{}, nil, nil
}
func (metaAdapter) ResumeArgs(string) []string { return nil }
func (metaAdapter) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	var native struct {
		Text string `json:"text"`
		Meta *struct {
			Kind      sessions.BlockKind `json:"kind"`
			Summary   string             `json:"summary"`
			Files     []sessions.DiffFileSummary
			Plan      []sessions.PlanStep
			Questions []sessions.QuestionItem
		} `json:"meta"`
	}
	if err := json.Unmarshal(line, &native); err != nil {
		return nil, nil
	}
	msg := sessions.Message{Role: "assistant", Text: native.Text}
	if native.Meta != nil {
		msg.Meta = &sessions.StructuredMeta{
			Kind: native.Meta.Kind, Summary: native.Meta.Summary,
			Files: native.Meta.Files, Plan: native.Meta.Plan, Questions: native.Meta.Questions,
		}
	}
	return []sessions.Message{msg}, nil
}

// redactionSecret is a private key body that must never reach the canonical
// history chain. A truncated key (no END) is the shape a clipped diff preview
// has, so the redactor must handle it through EOF.
const redactionSecret = `-----BEGIN OPENSSH PRIVATE KEY-----
b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW
QyNTUxOQAAACB4c2VjcmV0
`

const redactionToken = "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"

// credentialRecord is one native record whose every display field carries a
// credential: a Bearer token in the tool summary, an API key in a diff preview,
// a private key in the plan and a token in a question option.
func credentialRecord() []byte {
	meta := map[string]any{
		"kind":    "tool_result",
		"summary": "curl -H 'Authorization: Bearer " + redactionToken + "' https://api.example.test",
		"files": []map[string]any{{
			"path":    "deploy/.env",
			"preview": "+OPENAI_API_KEY=" + redactionToken,
		}},
		"plan": []map[string]any{{"step": redactionSecret, "status": "in_progress"}},
		"questions": []map[string]any{{
			"header": "确认", "prompt": "使用 " + redactionToken + " 吗？",
			"options": []string{"是（" + redactionToken + "）", "否"},
		}},
	}
	raw, _ := json.Marshal(map[string]any{
		"text": "执行 Authorization: Bearer " + redactionToken,
		"meta": meta,
	})
	return raw
}

// TestRecordRedactsStructuredMetaFields pins P0-3: every field the Hub renders
// from the canonical history is redacted, so a shell command, diff preview, plan
// or question cannot upload a credential in plaintext.
func TestRecordRedactsStructuredMetaFields(t *testing.T) {
	raw := credentialRecord()
	transcript, err := ReadTranscript(context.Background(), strings.NewReader(string(raw)+"\n"), metaAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript.Lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(transcript.Lines))
	}
	line := transcript.Lines[0]
	for _, secret := range []string{redactionToken, "BEGIN OPENSSH PRIVATE KEY", "OPENAI_API_KEY=" + redactionToken} {
		if strings.Contains(line, secret) {
			t.Fatalf("canonical record still contains %q: %s", secret, line)
		}
	}
	var record struct {
		Messages []struct {
			Text string `json:"text"`
			Meta struct {
				Summary   string `json:"summary"`
				Files     []struct{ Path, Preview string }
				Plan      []struct{ Step, Status string }
				Questions []struct {
					Header, Prompt string
					Options        []string
				}
			} `json:"meta"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(line), &record); err != nil {
		t.Fatalf("platform line is not valid JSON: %v\n%s", err, line)
	}
	if len(record.Messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(record.Messages))
	}
	msg := record.Messages[0]
	if !strings.Contains(msg.Meta.Summary, "[REDACTED:") {
		t.Fatalf("summary was not redacted: %q", msg.Meta.Summary)
	}
	if strings.Contains(msg.Meta.Summary, redactionToken) {
		t.Fatalf("summary token leaked: %q", msg.Meta.Summary)
	}
	if len(msg.Meta.Files) != 1 || strings.Contains(msg.Meta.Files[0].Preview, redactionToken) ||
		strings.Contains(msg.Meta.Files[0].Preview, "OPENAI_API_KEY="+redactionToken) {
		t.Fatalf("file preview leaked: %+v", msg.Meta.Files)
	}
	if len(msg.Meta.Plan) != 1 || strings.Contains(msg.Meta.Plan[0].Step, "PRIVATE KEY") {
		t.Fatalf("plan leaked the private key: %+v", msg.Meta.Plan)
	}
	if len(msg.Meta.Questions) != 1 || len(msg.Meta.Questions[0].Options) != 2 ||
		strings.Contains(msg.Meta.Questions[0].Options[0], redactionToken) ||
		strings.Contains(msg.Meta.Questions[0].Prompt, redactionToken) {
		t.Fatalf("question leaked: %+v", msg.Meta.Questions)
	}
}

// TestRecordRedactionDoesNotChangeNativeCut pins that extendCut still hashes the
// original native bytes: only the uploaded display line is redacted, so the
// native cut stays compatible with the source file and with the Hub.
func TestRecordRedactionDoesNotChangeNativeCut(t *testing.T) {
	raw := credentialRecord()
	source := string(raw) + "\n"
	transcript, err := ReadTranscript(context.Background(), strings.NewReader(source), metaAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	expected := extendCut(NativeCut{Hash: EmptyHead().Hash, AdapterVersion: RecordFormat}, []byte(source))
	if transcript.Cut != expected {
		t.Fatalf("cut changed by redaction: got %+v, want %+v", transcript.Cut, expected)
	}
	if transcript.Cut.Offset != int64(len(source)) || transcript.Cut.Records != 1 {
		t.Fatalf("cut does not cover the native bytes: %+v", transcript.Cut)
	}
	// The redacted platform line may differ in bytes, but the cut hash must be
	// computed from the original native record, never from the redacted line.
	lineCut := extendCut(NativeCut{Hash: EmptyHead().Hash, AdapterVersion: RecordFormat}, []byte(transcript.Lines[0]))
	if lineCut.Hash == transcript.Cut.Hash {
		t.Fatal("native cut was computed over the redacted platform line")
	}
}

// TestRecordRedactionIsIdempotent guards the tail readers: re-applying the
// same rules to an already canonical message must not redact the markers again.
func TestRecordRedactionIsIdempotent(t *testing.T) {
	raw := credentialRecord()
	transcript, err := ReadTranscript(context.Background(), strings.NewReader(string(raw)+"\n"), metaAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	var record Record
	if err := json.Unmarshal([]byte(transcript.Lines[0]), &record); err != nil {
		t.Fatal(err)
	}
	for i := range record.Messages {
		if got := redact.Message(record.Messages[i]); !reflect.DeepEqual(got, record.Messages[i]) {
			t.Fatalf("re-redacting message %d changed %+v -> %+v", i, record.Messages[i], got)
		}
	}
}
