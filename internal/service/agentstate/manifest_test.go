package agentstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/repository/local"
)

// testAdapter is a minimal extension point: it reuses the Claude native-format
// behaviour and only overrides the AgentData contract, the way a second Agent
// would add its own settings payload.
type testAdapter struct{ claudeAdapter }

func (testAdapter) ValidateData(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var data struct {
		Level *int `json:"level"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || data.Level == nil {
		return manifestError("test agentData 必须包含 level")
	}
	return nil
}

func withTestAdapter(t *testing.T) {
	t.Helper()
	const name = "test-agent"
	adapters[name] = testAdapter{}
	t.Cleanup(func() { delete(adapters, name) })
}

func testAdapterManifest() Manifest {
	m := validManifest()
	m.Agent = "test-agent"
	m.SessionKey = local.Key(m.Agent, m.NativeSessionID)
	m.AgentData = json.RawMessage(`{"level":2}`)
	return m
}

func validManifest() Manifest {
	dir := EncodeProjectDir(testCWD)
	id := testSessionID
	return Manifest{
		Format:           ManifestFormat,
		Agent:            Agent,
		CLIVersion:       "2.1.316",
		NativeSessionID:  id,
		SessionKey:       local.Key(Agent, id),
		SourceOS:         "windows",
		SourceCWD:        testCWD,
		SourceProjectDir: dir,
		Files: []File{
			{Path: "projects/" + dir + "/" + id + ".jsonl", Kind: KindTranscript, SHA256: strings.Repeat("a", 64)},
			{Path: "projects/" + dir + "/" + id + "/subagents/agent-1.jsonl", Kind: KindSubagentTranscript, SHA256: strings.Repeat("b", 64)},
		},
		CreatedAt: time.Unix(0, 0).UTC(),
	}
}

func TestValidateManifestAcceptsValidPackage(t *testing.T) {
	if err := ValidateManifest(validManifest()); err != nil {
		t.Fatal(err)
	}
}

func TestValidateManifestRejectsInvalidPackages(t *testing.T) {
	dir := EncodeProjectDir(testCWD)
	id := testSessionID
	cases := []struct {
		name   string
		mutate func(*Manifest)
		want   error
	}{
		{"format", func(m *Manifest) { m.Format = "other" }, ErrInvalidManifest},
		{"agent", func(m *Manifest) { m.Agent = "unknown-agent" }, ErrUnsupportedAgent},
		{"session id", func(m *Manifest) { m.NativeSessionID = "not-a-uuid" }, ErrInvalidManifest},
		{"session key", func(m *Manifest) { m.SessionKey = "deadbeef" }, ErrInvalidManifest},
		{"source os", func(m *Manifest) { m.SourceOS = "plan9" }, ErrInvalidManifest},
		{"empty cwd", func(m *Manifest) { m.SourceCWD = "" }, ErrInvalidManifest},
		{"empty project dir", func(m *Manifest) { m.SourceProjectDir = "" }, ErrInvalidManifest},
		{"project dir mismatch", func(m *Manifest) { m.SourceProjectDir = "other" }, ErrInvalidManifest},
		{"bad version", func(m *Manifest) { m.CLIVersion = "nope" }, ErrInvalidManifest},
		{"old version", func(m *Manifest) { m.CLIVersion = "2.1.295" }, ErrCLIVersionUnsupported},
		{"future version", func(m *Manifest) { m.CLIVersion = "2.2.0" }, ErrCLIVersionUnsupported},
		{"no files", func(m *Manifest) { m.Files = nil }, ErrInvalidManifest},
		{"two transcripts", func(m *Manifest) { m.Files = append(m.Files, m.Files[0]) }, ErrInvalidManifest},
		{"duplicate path", func(m *Manifest) { m.Files[1].Path = m.Files[0].Path }, ErrInvalidManifest},
		{"unknown kind", func(m *Manifest) { m.Files[1].Kind = "mystery" }, ErrInvalidManifest},
		{"bad digest", func(m *Manifest) { m.Files[1].SHA256 = "xyz" }, ErrInvalidManifest},
		{"backslash", func(m *Manifest) { m.Files[1].Path = "projects\\" + dir }, ErrInvalidManifest},
		{"parent segment", func(m *Manifest) { m.Files[1].Path = "projects/" + dir + "/" + id + "/../x" }, ErrInvalidManifest},
		{"absolute", func(m *Manifest) { m.Files[1].Path = "/projects/" + dir + "/" + id + "/x" }, ErrInvalidManifest},
		{"drive prefix", func(m *Manifest) { m.Files[1].Path = "C:/projects/" + dir + "/" + id + "/x" }, ErrInvalidManifest},
		{"companion outside session", func(m *Manifest) { m.Files[1].Path = "projects/" + dir + "/other/x" }, ErrInvalidManifest},
		{"transcript wrong name", func(m *Manifest) { m.Files[0].Path = "projects/" + dir + "/other.jsonl" }, ErrInvalidManifest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := validManifest()
			tc.mutate(&manifest)
			err := ValidateManifest(manifest)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestValidateManifestAllowsWindowsProjectDirCaseDifference(t *testing.T) {
	manifest := validManifest()
	manifest.SourceProjectDir = strings.ToLower(manifest.SourceProjectDir)
	if err := ValidateManifest(manifest); err != nil {
		t.Fatalf("lowercased Windows source project dir must be accepted: %v", err)
	}
}

func TestMarshalManifestIsDeterministic(t *testing.T) {
	first := validManifest()
	second := validManifest()
	second.Files[0], second.Files[1] = second.Files[1], second.Files[0]

	firstJSON, err := MarshalManifest(first)
	if err != nil {
		t.Fatal(err)
	}
	secondJSON, err := MarshalManifest(second)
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
	withTestAdapter(t)
	if err := ValidateManifest(testAdapterManifest()); err != nil {
		t.Fatal(err)
	}

	bad := testAdapterManifest()
	bad.AgentData = json.RawMessage(`{"other":true}`)
	if err := ValidateManifest(bad); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateManifestRejectsBadAgentData(t *testing.T) {
	withTestAdapter(t)
	cases := []struct {
		name string
		data json.RawMessage
	}{
		{"invalid json", json.RawMessage("{")},
		{"oversized", json.RawMessage(`{"level":1,"pad":"` + strings.Repeat("x", maxAgentDataBytes) + `"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := testAdapterManifest()
			m.AgentData = tc.data
			if err := ValidateManifest(m); !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestValidateManifestRejectsAgentDataForClaude(t *testing.T) {
	m := validManifest()
	m.AgentData = json.RawMessage(`{"level":2}`)
	if err := ValidateManifest(m); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("error = %v", err)
	}
}

func TestMarshalManifestCompactsAgentDataIntoDigest(t *testing.T) {
	withTestAdapter(t)
	spaced := testAdapterManifest()
	spaced.AgentData = json.RawMessage("{ \"level\" : 2 }")
	tight := testAdapterManifest()

	spacedJSON, err := MarshalManifest(spaced)
	if err != nil {
		t.Fatal(err)
	}
	tightJSON, err := MarshalManifest(tight)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(spacedJSON, tightJSON) {
		t.Fatalf("agentData whitespace changed the manifest bytes:\n%s\n%s", spacedJSON, tightJSON)
	}

	changed := testAdapterManifest()
	changed.AgentData = json.RawMessage(`{"level":3}`)
	changedJSON, err := MarshalManifest(changed)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(changedJSON, tightJSON) {
		t.Fatal("agentData must participate in the manifest digest")
	}
}

func TestReadManifestRoundTrip(t *testing.T) {
	manifest := validManifest()
	data, err := MarshalManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.NativeSessionID != manifest.NativeSessionID || len(got.Files) != len(manifest.Files) {
		t.Fatalf("round trip = %+v", got)
	}
	if _, err := ReadManifest([]byte("{")); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("invalid JSON error = %v", err)
	}
}
