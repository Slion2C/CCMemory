package execution

import "testing"

func TestUnconfirmedInputReason(t *testing.T) {
	tests := []struct {
		name  string
		input []ExecutionView
		want  string
	}{
		{name: "no execution row", want: ""},
		{
			name:  "delivered input",
			input: []ExecutionView{{Key: "lin-source", Inputs: []QueuedInput{{ID: "i1", State: "delivered"}}}},
			want:  "",
		},
		{
			name:  "queued input",
			input: []ExecutionView{{Key: "lin-source", Inputs: []QueuedInput{{ID: "i1", State: "queued"}}}},
			want:  "源会话仍有未确认的输入",
		},
		{
			name:  "input lock held",
			input: []ExecutionView{{Key: "lin-source", InputHolder: "device:dev-source"}},
			want:  "源会话仍有等待确认的输入",
		},
		{
			name:  "other lineage",
			input: []ExecutionView{{Key: "lin-other", InputHolder: "device:dev-source"}},
			want:  "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := UnconfirmedInputReason(tt.input, "lin-source"); got != tt.want {
				t.Fatalf("reason = %q, want %q", got, tt.want)
			}
		})
	}
}
