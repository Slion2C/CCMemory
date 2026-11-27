package pi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
)

type fakeCAS struct {
	mu   sync.Mutex
	dir  string
	seen map[string]string
}

func newFakeCAS(t *testing.T) *fakeCAS {
	t.Helper()
	return &fakeCAS{dir: t.TempDir(), seen: map[string]string{}}
}

func (c *fakeCAS) upload(_ context.Context, path, kind string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(c.dir, digest), data, 0o600); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.seen[digest] = kind
	c.mu.Unlock()
	return digest, nil
}

func (c *fakeCAS) fetch(_ context.Context, digest, dest string) error {
	data, err := os.ReadFile(filepath.Join(c.dir, digest))
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0o600)
}

func (c *fakeCAS) kinds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.seen))
	for _, kind := range c.seen {
		out = append(out, kind)
	}
	return out
}

func TestStateExportRestoreRewritesOnlyHeaderCWD(t *testing.T) {
	sourceCWD := canonicalStateDir(t, filepath.Join(t.TempDir(), "source"))
	home, path := sessionFixture(t, sourceCWD, "Parser fix")
	sourceBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	session := sessions.Session{
		Key:   sessions.Key(Agent, testSessionID),
		ID:    testSessionID,
		Agent: Agent,
		CWD:   sourceCWD,
		File:  path,
		Home:  home,
	}

	engine := agentstate.New(State{})
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	m := result.Manifest
	if m.Agent != Agent || m.NativeSessionID != testSessionID || m.SourceCWD != sourceCWD {
		t.Fatalf("manifest identity = %+v", m)
	}
	if m.CLIVersion != MinCLIVersion {
		t.Fatalf("CLIVersion = %q, want %q", m.CLIVersion, MinCLIVersion)
	}
	if m.SourceProjectDir != EncodeSessionDir(sourceCWD) {
		t.Fatalf("SourceProjectDir = %q, want %q", m.SourceProjectDir, EncodeSessionDir(sourceCWD))
	}
	if len(m.Files) != 1 || m.Files[0].Kind != agentstate.KindTranscript {
		t.Fatalf("files = %+v", m.Files)
	}
	var data agentData
	if err := json.Unmarshal(m.AgentData, &data); err != nil || data.SessionFormatVersion != 3 {
		t.Fatalf("agentData = %s (%v)", m.AgentData, err)
	}
	if kinds := cas.kinds(); len(kinds) != 2 { // transcript object + manifest
		t.Fatalf("uploaded kinds = %v", kinds)
	}

	targetCWD := canonicalStateDir(t, filepath.Join(t.TempDir(), "target"))
	if err := os.MkdirAll(targetCWD, 0o755); err != nil {
		t.Fatal(err)
	}
	targetHome := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(targetHome); err == nil {
		targetHome = resolved
	}
	target := agentstate.Target{
		Home:         targetHome,
		CWD:          targetCWD,
		OS:           runtime.GOOS,
		AgentVersion: "1.1.0",
		AuthReady:    true,
	}
	staged, err := engine.Stage(context.Background(), m, "", cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	plan, err := engine.PlanRestore(m, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(target.Home, "sessions", EncodeSessionDir(targetCWD), filepath.Base(path))
	header, err := ReadHeader(restored)
	if err != nil {
		t.Fatal(err)
	}
	if header.CWD != targetCWD || header.ID != testSessionID {
		t.Fatalf("restored header = %+v", header)
	}
	restoredBytes, err := os.ReadFile(restored)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(restoredBytes, []byte("\n")) != bytes.Count(sourceBefore, []byte("\n")) {
		t.Fatal("restore changed the record count")
	}
	if bytes.Contains(restoredBytes, []byte(sourceCWD)) {
		t.Fatal("restored file still contains the source cwd")
	}
	if !bytes.Contains(restoredBytes, []byte("fix the parser bug")) {
		t.Fatal("restored file lost conversation content")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, sourceBefore) {
		t.Fatal("export/restore modified the source file")
	}

	rel, err := (State{}).TargetRel(m, m.Files[0].Path, targetCWD)
	if err != nil || rel != "sessions/"+EncodeSessionDir(targetCWD)+"/"+filepath.Base(path) {
		t.Fatalf("TargetRel = %q, %v", rel, err)
	}
}

func TestRewriteTranscriptCopiesOtherRecordsVerbatim(t *testing.T) {
	sourceCWD := filepath.Join(t.TempDir(), "source")
	_, path := sessionFixture(t, sourceCWD, "Parser fix")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	targetCWD := filepath.Join(t.TempDir(), "target")
	var out bytes.Buffer
	stats, err := RewriteTranscript(context.Background(), &out, bytes.NewReader(raw), agentstate.RewriteOptions{
		SessionID: testSessionID,
		SourceCWD: sourceCWD,
		SourceOS:  runtime.GOOS,
		TargetCWD: targetCWD,
	})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Rewritten != 1 || !stats.HasCWD() {
		t.Fatalf("stats = %+v", stats)
	}
	header, err := ReadHeaderFromBytes(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if header.CWD != targetCWD {
		t.Fatalf("rewritten cwd = %q", header.CWD)
	}
	sourceLines := strings.SplitAfter(string(raw), "\n")
	targetLines := strings.SplitAfter(out.String(), "\n")
	if len(sourceLines) != len(targetLines) {
		t.Fatalf("line count = %d, want %d", len(targetLines), len(sourceLines))
	}
	for i := 1; i < len(sourceLines); i++ {
		if sourceLines[i] != targetLines[i] {
			t.Fatalf("line %d changed", i+1)
		}
	}

	if _, err := RewriteTranscript(context.Background(), &bytes.Buffer{}, bytes.NewReader(raw), agentstate.RewriteOptions{
		SessionID: "00000000-0000-4000-8000-000000000000",
		SourceCWD: sourceCWD,
		SourceOS:  runtime.GOOS,
		TargetCWD: targetCWD,
	}); err == nil {
		t.Fatal("rewrite accepted a mismatched session id")
	}
}

func TestStateValidationRejectsMismatchedLayout(t *testing.T) {
	cwd := filepath.Join(t.TempDir(), "source")
	home, path := sessionFixture(t, cwd, "")
	layout, err := (State{}).Layout(sessions.Session{
		Key: sessions.Key(Agent, testSessionID), ID: testSessionID,
		Agent: Agent, CWD: cwd, File: path, Home: home,
	})
	if err != nil {
		t.Fatal(err)
	}
	files, skipped, err := (State{}).Collect(layout)
	if err != nil || len(files) != 1 || len(skipped) != 0 {
		t.Fatalf("Collect = %+v %v %v", files, skipped, err)
	}
	info, err := (State{}).RecordInfo(jsonLine(t, map[string]any{
		"type": "session", "id": testSessionID, "cwd": cwd, "version": 3,
	}))
	if err != nil || info.SessionID != testSessionID || info.CWD != cwd || info.Version != MinCLIVersion {
		t.Fatalf("RecordInfo = %+v, %v", info, err)
	}
	sourceCWD, err := (State{}).SourceCWD(map[string]agentstate.Scan{
		files[0].Logical: {Records: 1, CWDs: map[string]int{cwd: 1}},
	}, layout, runtime.GOOS)
	if err != nil || sourceCWD != cwd {
		t.Fatalf("SourceCWD = %q, %v", sourceCWD, err)
	}

	manifest := agentstate.Manifest{
		Format:           agentstate.ManifestFormat,
		Agent:            Agent,
		CLIVersion:       MinCLIVersion,
		NativeSessionID:  testSessionID,
		SessionKey:       sessions.Key(Agent, testSessionID),
		SourceOS:         runtime.GOOS,
		SourceCWD:        cwd,
		SourceProjectDir: EncodeSessionDir(cwd) + "-wrong",
		Files:            []agentstate.File{{Path: files[0].Logical, Kind: agentstate.KindTranscript}},
		CreatedAt:        time.Now().UTC(),
	}
	if err := (State{}).ValidateManifest(manifest); err == nil {
		t.Fatal("ValidateManifest accepted a mismatched source project directory")
	}
	if err := (State{}).ValidateData(json.RawMessage(`{"sessionFormatVersion":4}`)); err == nil {
		t.Fatal("ValidateData accepted an unknown session format version")
	}
}

// ReadHeaderFromBytes is a test-only convenience for the rewrite assertion.
func ReadHeaderFromBytes(data []byte) (Header, error) {
	line, _, _ := bytes.Cut(data, []byte("\n"))
	var header Header
	err := json.Unmarshal(line, &header)
	return header, err
}

// canonicalStateDir creates a directory and resolves the short 8.3 path some
// Windows CI temp directories use, so restored and expected paths compare equal.
func canonicalStateDir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}
