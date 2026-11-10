package statetest

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	claude "agentrepo/internal/agents/claude"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

// testAdapter is a minimal extension point: it reuses the Claude native-format
// behaviour and only overrides the AgentData contract, the way a second Agent
// would add its own settings payload.
type testAdapter struct{ claude.State }

func (testAdapter) ValidateData(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var data struct {
		Level *int `json:"level"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || data.Level == nil {
		return agentstate.ManifestError("test agentData 必须包含 level")
	}
	return nil
}

func testAdapterManifest() agentstate.Manifest {
	m := validManifest()
	m.Agent = "test-agent"
	m.SessionKey = sessions.Key(m.Agent, m.NativeSessionID)
	m.AgentData = json.RawMessage(`{"level":2}`)
	return m
}

func validManifest() agentstate.Manifest {
	dir := claude.EncodeProjectDir(testCWD)
	id := testSessionID
	return agentstate.Manifest{
		Format:           agentstate.ManifestFormat,
		Agent:            claude.Agent,
		CLIVersion:       "2.1.316",
		NativeSessionID:  id,
		SessionKey:       sessions.Key(claude.Agent, id),
		SourceOS:         "windows",
		SourceCWD:        testCWD,
		SourceProjectDir: dir,
		Files: []agentstate.File{
			{Path: "projects/" + dir + "/" + id + ".jsonl", Kind: agentstate.KindTranscript, SHA256: strings.Repeat("a", 64)},
			{Path: "projects/" + dir + "/" + id + "/subagents/agent-1.jsonl", Kind: agentstate.KindSubagentTranscript, SHA256: strings.Repeat("b", 64)},
		},
		CreatedAt: time.Unix(0, 0).UTC(),
	}
}

func TestValidateManifestAcceptsValidPackage(t *testing.T) {
	if err := testStateEngine().ValidateManifest(validManifest()); err != nil {
		t.Fatal(err)
	}
}

func TestValidateManifestRejectsInvalidPackages(t *testing.T) {
	dir := claude.EncodeProjectDir(testCWD)
	id := testSessionID
	cases := []struct {
		name   string
		mutate func(*agentstate.Manifest)
		want   error
	}{
		{"format", func(m *agentstate.Manifest) { m.Format = "other" }, agentstate.ErrInvalidManifest},
		{"agent", func(m *agentstate.Manifest) { m.Agent = "unknown-agent" }, agentstate.ErrUnsupportedAgent},
		{"session id", func(m *agentstate.Manifest) { m.NativeSessionID = "not-a-uuid" }, agentstate.ErrInvalidManifest},
		{"session key", func(m *agentstate.Manifest) { m.SessionKey = "deadbeef" }, agentstate.ErrInvalidManifest},
		{"source os", func(m *agentstate.Manifest) { m.SourceOS = "plan9" }, agentstate.ErrInvalidManifest},
		{"empty cwd", func(m *agentstate.Manifest) { m.SourceCWD = "" }, agentstate.ErrInvalidManifest},
		{"empty project dir", func(m *agentstate.Manifest) { m.SourceProjectDir = "" }, agentstate.ErrInvalidManifest},
		{"project dir mismatch", func(m *agentstate.Manifest) { m.SourceProjectDir = "other" }, agentstate.ErrInvalidManifest},
		{"bad version", func(m *agentstate.Manifest) { m.CLIVersion = "nope" }, agentstate.ErrInvalidManifest},
		{"old version", func(m *agentstate.Manifest) { m.CLIVersion = "2.1.295" }, agentstate.ErrCLIVersionUnsupported},
		{"future version", func(m *agentstate.Manifest) { m.CLIVersion = "2.2.0" }, agentstate.ErrCLIVersionUnsupported},
		{"no files", func(m *agentstate.Manifest) { m.Files = nil }, agentstate.ErrInvalidManifest},
		{"two transcripts", func(m *agentstate.Manifest) { m.Files = append(m.Files, m.Files[0]) }, agentstate.ErrInvalidManifest},
		{"duplicate path", func(m *agentstate.Manifest) { m.Files[1].Path = m.Files[0].Path }, agentstate.ErrInvalidManifest},
		{"unknown kind", func(m *agentstate.Manifest) { m.Files[1].Kind = "mystery" }, agentstate.ErrInvalidManifest},
		{"bad digest", func(m *agentstate.Manifest) { m.Files[1].SHA256 = "xyz" }, agentstate.ErrInvalidManifest},
		{"backslash", func(m *agentstate.Manifest) { m.Files[1].Path = "projects\\" + dir }, agentstate.ErrInvalidManifest},
		{"parent segment", func(m *agentstate.Manifest) { m.Files[1].Path = "projects/" + dir + "/" + id + "/../x" }, agentstate.ErrInvalidManifest},
		{"absolute", func(m *agentstate.Manifest) { m.Files[1].Path = "/projects/" + dir + "/" + id + "/x" }, agentstate.ErrInvalidManifest},
		{"drive prefix", func(m *agentstate.Manifest) { m.Files[1].Path = "C:/projects/" + dir + "/" + id + "/x" }, agentstate.ErrInvalidManifest},
		{"companion outside session", func(m *agentstate.Manifest) { m.Files[1].Path = "projects/" + dir + "/other/x" }, agentstate.ErrInvalidManifest},
		{"transcript wrong name", func(m *agentstate.Manifest) { m.Files[0].Path = "projects/" + dir + "/other.jsonl" }, agentstate.ErrInvalidManifest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := validManifest()
			tc.mutate(&manifest)
			err := testStateEngine().ValidateManifest(manifest)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestValidateManifestAllowsWindowsProjectDirCaseDifference(t *testing.T) {
	manifest := validManifest()
	manifest.SourceProjectDir = strings.ToLower(manifest.SourceProjectDir)
	if err := testStateEngine().ValidateManifest(manifest); err != nil {
		t.Fatalf("lowercased Windows source project dir must be accepted: %v", err)
	}
}

func TestMarshalManifestIsDeterministic(t *testing.T) {
	first := validManifest()
	second := validManifest()
	second.Files[0], second.Files[1] = second.Files[1], second.Files[0]

	firstJSON, err := testStateEngine().MarshalManifest(first)
	if err != nil {
		t.Fatal(err)
	}
	secondJSON, err := testStateEngine().MarshalManifest(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("manifest bytes depend on file order:\n%s\n%s", firstJSON, secondJSON)
	}
	if !bytes.HasSuffix(firstJSON, []byte("\n")) {
		t.Fatal("manifest must end with a newline")
	}
}

func TestValidateManifestAcceptsAdapterDataForItsAgent(t *testing.T) {
	if err := testStateEngine().ValidateManifest(testAdapterManifest()); err != nil {
		t.Fatal(err)
	}

	bad := testAdapterManifest()
	bad.AgentData = json.RawMessage(`{"other":true}`)
	if err := testStateEngine().ValidateManifest(bad); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateManifestRejectsBadAgentData(t *testing.T) {
	cases := []struct {
		name string
		data json.RawMessage
	}{
		{"invalid json", json.RawMessage("{")},
		{"oversized", json.RawMessage(`{"level":1,"pad":"` + strings.Repeat("x", agentstate.MaxAgentDataBytes) + `"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := testAdapterManifest()
			m.AgentData = tc.data
			if err := testStateEngine().ValidateManifest(m); !errors.Is(err, agentstate.ErrInvalidManifest) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestValidateManifestRejectsAgentDataForClaude(t *testing.T) {
	m := validManifest()
	m.AgentData = json.RawMessage(`{"level":2}`)
	if err := testStateEngine().ValidateManifest(m); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("error = %v", err)
	}
}

func TestMarshalManifestCompactsAgentDataIntoDigest(t *testing.T) {
	spaced := testAdapterManifest()
	spaced.AgentData = json.RawMessage("{ \"level\" : 2 }")
	tight := testAdapterManifest()

	spacedJSON, err := testStateEngine().MarshalManifest(spaced)
	if err != nil {
		t.Fatal(err)
	}
	tightJSON, err := testStateEngine().MarshalManifest(tight)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(spacedJSON, tightJSON) {
		t.Fatalf("agentData whitespace changed the manifest bytes:\n%s\n%s", spacedJSON, tightJSON)
	}

	changed := testAdapterManifest()
	changed.AgentData = json.RawMessage(`{"level":3}`)
	changedJSON, err := testStateEngine().MarshalManifest(changed)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(changedJSON, tightJSON) {
		t.Fatal("agentData must participate in the manifest digest")
	}
}

func TestReadManifestRoundTrip(t *testing.T) {
	manifest := validManifest()
	data, err := testStateEngine().MarshalManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := testStateEngine().ReadManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.NativeSessionID != manifest.NativeSessionID || len(got.Files) != len(manifest.Files) {
		t.Fatalf("round trip = %+v", got)
	}
	if _, err := testStateEngine().ReadManifest([]byte("{")); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("invalid JSON error = %v", err)
	}
}

func (testAdapter) Name() string { return "test-agent" }
