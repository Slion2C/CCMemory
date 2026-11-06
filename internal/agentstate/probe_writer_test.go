package agentstate

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProbeWriterPreservesAuthJSONWithLongHomePaths(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{"loggedIn": true, "authMethod": "api_key", "projectsDirectory": "C:/Users/test/" + strings.Repeat("nested/", 60) + "projects", "configDirectory": "C:/Users/test/" + strings.Repeat("nested/", 60)})
	var w probeWriter
	_, _ = w.Write(raw)
	if !json.Valid([]byte(w.String())) {
		t.Fatal("valid long auth JSON was truncated")
	}
}

func TestProbeWriterBoundsExcessiveOutput(t *testing.T) {
	var w probeWriter
	_, _ = w.Write([]byte(strings.Repeat("x", maxProbeBytes+1)))
	if !w.truncated || len(w.String()) != maxProbeBytes {
		t.Fatal("unbounded probe output")
	}
}
