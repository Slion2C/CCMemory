package handoffadapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents/agy"
)

func TestAgyStreamInputAndParse(t *testing.T) {
	in, err := buildAgyStreamInput("hello handoff")
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Event   string `json:"event"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(in, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Event != "user" || decoded.Message.Role != "user" || decoded.Message.Content != "hello handoff" {
		t.Fatalf("unexpected stream input: %+v", decoded)
	}

	rawOut := `{"event":"init","conversation_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
{"event":"step_update","step_update":{"conversation_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","step_type":"agent_response","text_delta":"part1 "}}
{"event":"result","result":{"conversation_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","status":"SUCCESS","response":"part1 done"}}
`
	res, err := parseAgyStream([]byte(rawOut))
	if err != nil {
		t.Fatal(err)
	}
	if res.conversationID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" || !res.succeeded || res.responseBody() != "part1 done" {
		t.Fatalf("unexpected parsed stream: %+v", res)
	}
}

func TestAgySourceUserMessages(t *testing.T) {
	home := t.TempDir()
	id := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	trPath := agy.NativeTranscriptPath(home, id)
	if err := os.MkdirAll(filepath.Dir(trPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nFirst prompt\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Answer"}
{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nSecond prompt\n</USER_REQUEST>"}
`
	if err := os.WriteFile(trPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	src := &agySourceNative{}
	msgs, err := src.UserMessages(home, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0] != "First prompt" || msgs[1] != "Second prompt" {
		t.Fatalf("UserMessages = %+v", msgs)
	}
}
