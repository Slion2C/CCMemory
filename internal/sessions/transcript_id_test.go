package sessions

import (
	"strings"
	"testing"
)

type stubCustomIDAdapter struct {
	TranscriptAdapter
	allow func(string) bool
}

func (s stubCustomIDAdapter) ValidSessionID(id string) bool {
	return s.allow(id)
}

func TestValidSessionIDFor(t *testing.T) {
	sesAdapter := stubCustomIDAdapter{
		allow: func(id string) bool { return strings.HasPrefix(id, "ses_") },
	}
	permissiveAdapter := stubCustomIDAdapter{
		allow: func(string) bool { return true },
	}
	const validUUID = "0194b4d8-1234-7000-8000-000000000001"

	tests := []struct {
		name    string
		adapter TranscriptAdapter
		id      string
		want    bool
	}{
		{name: "custom ses id accepted", adapter: sesAdapter, id: "ses_123abc", want: true},
		{name: "custom id rejects non matching", adapter: sesAdapter, id: validUUID, want: false},
		{name: "rejects forward slash even if validator allows", adapter: permissiveAdapter, id: "ses/123", want: false},
		{name: "rejects backslash even if validator allows", adapter: permissiveAdapter, id: `ses\123`, want: false},
		{name: "rejects dotdot even if validator allows", adapter: permissiveAdapter, id: "ses..123", want: false},
		{name: "rejects nul even if validator allows", adapter: permissiveAdapter, id: "ses\x00123", want: false},
		{name: "rejects oversized id even if validator allows", adapter: permissiveAdapter, id: strings.Repeat("a", 129), want: false},
		{name: "nil adapter enforces uuid", adapter: nil, id: validUUID, want: true},
		{name: "nil adapter rejects ses id", adapter: nil, id: "ses_123abc", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidSessionIDFor(tc.adapter, tc.id); got != tc.want {
				t.Fatalf("ValidSessionIDFor(%q) = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}
