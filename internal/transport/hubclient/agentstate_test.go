package hubclient

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentrepo/internal/agentcatalog"
	claude "agentrepo/internal/agents/claude"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

const (
	stateTestSessionID = "0b9f1c2e-aaaa-4222-8333-444455556666"
	stateTestCWD       = "/work/a"
)

// newStateSession writes one native Claude session into a temporary home. The
// cwd is the hub's paired repo so the exported blobs pass authorization.
func newStateSession(t *testing.T) sessions.Session {
	t.Helper()
	home := t.TempDir()
	projectDir := claude.EncodeProjectDir(stateTestCWD)
	mainPath := filepath.Join(home, "projects", projectDir, stateTestSessionID+".jsonl")
	records := []string{
		`{"type":"user","sessionId":"` + stateTestSessionID + `","cwd":"/work/a","version":"2.1.316","message":{"role":"user","content":"state-package"}}`,
		`{"type":"assistant","sessionId":"` + stateTestSessionID + `","cwd":"/work/a","version":"2.1.316","message":{"role":"assistant","content":"ok"}}`,
	}
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte(strings.Join(records, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	toolResult := filepath.Join(home, "projects", projectDir, stateTestSessionID, "tool-results", "call-1.txt")
	if err := os.MkdirAll(filepath.Dir(toolResult), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(toolResult, []byte("tool output\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return sessions.Session{
		Key:   sessions.Key(claude.Agent, stateTestSessionID),
		ID:    stateTestSessionID,
		Agent: claude.Agent,
		CWD:   stateTestCWD,
		File:  mainPath,
		Home:  home,
	}
}

func TestAgentStateRoundTripsThroughHubBlobs(t *testing.T) {
	h := newBlobTestHub(t)
	client := blobClient(h)
	session := newStateSession(t)

	var kinds []string
	upload := func(ctx context.Context, path, kind string) (string, error) {
		kinds = append(kinds, kind)
		return client.Upload(ctx, path, BlobMeta{
			Project: stateTestCWD,
			// #21 supplies the hub-known session key; this slice uploads without
			// it so blobs stay authorized by device and repo alone.
			SessionKey: "",
			Kind:       kind,
		})
	}
	result, err := agentcatalog.Default().StateEngine().Export(context.Background(), session, upload)
	if err != nil {
		t.Fatal(err)
	}
	if len(kinds) == 0 || kinds[len(kinds)-1] != agentstate.KindManifest {
		t.Fatalf("upload order = %v; the manifest must be last", kinds)
	}

	fetch := func(ctx context.Context, digest, dest string) error {
		return client.Download(ctx, digest, dest)
	}
	staged, err := agentcatalog.Default().StateEngine().Stage(context.Background(), result.Manifest, t.TempDir(), fetch)
	if err != nil {
		t.Fatal(err)
	}

	targetHome := t.TempDir()
	targetCWD := t.TempDir()
	target := agentstate.Target{
		Home:         targetHome,
		CWD:          targetCWD,
		OS:           runtime.GOOS,
		AgentVersion: "2.1.316",
		AuthReady:    true,
		AuthMethod:   "oauth_token",
	}
	plan, err := agentcatalog.Default().StateEngine().PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := agentcatalog.Default().StateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	resolved, err := filepath.EvalSymlinks(targetCWD)
	if err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(targetHome, "projects", claude.EncodeProjectDir(resolved), stateTestSessionID+".jsonl")
	data, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(data), "\n"), "\n") {
		var record struct {
			CWD string `json:"cwd"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record.CWD != resolved {
			t.Fatalf("cwd = %q, want %q", record.CWD, resolved)
		}
	}
	toolResult := filepath.Join(targetHome, "projects", claude.EncodeProjectDir(resolved), stateTestSessionID, "tool-results", "call-1.txt")
	if got, err := os.ReadFile(toolResult); err != nil || string(got) != "tool output\n" {
		t.Fatalf("tool result = %q, %v", got, err)
	}
}

func TestAgentStateUploadRejectsUnknownSessionKey(t *testing.T) {
	h := newBlobTestHub(t)
	file := writeBlobPayload(t, []byte("needs a known session"))
	_, err := blobClient(h).Upload(context.Background(), file, BlobMeta{
		Project:    stateTestCWD,
		SessionKey: "unknown-session-key",
		Kind:       agentstate.KindTranscript,
	})
	if err == nil {
		t.Fatal("a non-empty session key the hub does not know must fail until #21 lands")
	}
	// The hub denies an unknown key like an unauthorized repo so it cannot be
	// used to probe which sessions exist. Either way the upload stops here.
	if !strings.Contains(err.Error(), "403") && !strings.Contains(err.Error(), "404") {
		t.Fatalf("error = %v", err)
	}
}
