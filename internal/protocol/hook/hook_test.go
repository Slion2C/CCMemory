package hook

import "testing"

func TestFromAgentPayloadNormalizesBothFormats(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		event  Event
		ok     bool
		active string
	}{
		{
			name:   "claude session start",
			raw:    `{"hook_event_name":"SessionStart","session_id":"abc","transcript_path":"/x/y.jsonl","cwd":"/p"}`,
			event:  EventSessionStart,
			ok:     true,
			active: "idle",
		},
		{
			name:   "claude tool start",
			raw:    `{"hook_event_name":"PreToolUse","tool_name":"Bash"}`,
			event:  EventToolStart,
			ok:     true,
			active: "running_tool",
		},
		{
			name:   "claude stop",
			raw:    `{"hook_event_name":"Stop"}`,
			event:  EventStop,
			ok:     true,
			active: "idle",
		},
		{
			name:   "codex hyphen names are the same events",
			raw:    `{"event":"pre-tool-use","tool_name":"shell"}`,
			event:  EventToolStart,
			ok:     true,
			active: "running_tool",
		},
		{
			name:   "codex permission request",
			raw:    `{"event":"permission-request"}`,
			event:  EventApproval,
			ok:     true,
			active: "awaiting_approval",
		},
		{
			name:   "claude permission notification",
			raw:    `{"hook_event_name":"Notification","message":"Claude needs your permission to use Bash"}`,
			event:  EventApproval,
			ok:     true,
			active: "awaiting_approval",
		},
		{
			name: "plain notification is not a blocked turn",
			raw:  `{"hook_event_name":"Notification","message":"Claude is waiting for your input"}`,
			ok:   false,
		},
		{
			name: "unknown event is dropped",
			raw:  `{"hook_event_name":"PostCompactExtra"}`,
			ok:   false,
		},
		{
			name: "garbage is dropped",
			raw:  `not json`,
			ok:   false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			payload, ok := FromAgentPayload([]byte(c.raw))
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v (%+v)", ok, c.ok, payload)
			}
			if !ok {
				return
			}
			if payload.Event != c.event {
				t.Fatalf("event = %q, want %q", payload.Event, c.event)
			}
			if got := payload.Activity(); got != c.active {
				t.Fatalf("activity = %q, want %q", got, c.active)
			}
		})
	}
}

func TestSessionStartCarriesIdentity(t *testing.T) {
	payload, ok := FromAgentPayload([]byte(`{"hook_event_name":"SessionStart","session_id":" sess-1 ","transcript_path":" C:/t/a.jsonl "}`))
	if !ok || payload.SessionID != "sess-1" || payload.TranscriptPath != "C:/t/a.jsonl" {
		t.Fatalf("payload = %+v ok=%v", payload, ok)
	}
}
