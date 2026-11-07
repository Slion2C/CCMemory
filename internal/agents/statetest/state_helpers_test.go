package statetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	claude "agentrepo/internal/agents/claude"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

const (
	testSessionID = "0b9f1c2e-1111-4222-8333-444455556666"
	testCWD       = `E:\project\AgentRepo`
)

// fakeCAS stores uploaded files by their digest and serves them back, so tests
// exercise the real export/stage contract without an HTTP hub.
type fakeCAS struct {
	mu      sync.Mutex
	dir     string
	uploads []string
	over    map[string]string // path base -> digest to return instead
}

func newFakeCAS(t *testing.T) *fakeCAS {
	t.Helper()
	return &fakeCAS{dir: t.TempDir()}
}

func (c *fakeCAS) upload(_ context.Context, path, kind string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if override, ok := c.over[filepath.Base(path)]; ok {
		return override, nil
	}
	if err := os.WriteFile(filepath.Join(c.dir, digest), data, 0o600); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.uploads = append(c.uploads, kind)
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

type claudeFixture struct {
	home       string
	cwd        string
	sessionID  string
	projectDir string
	mainPath   string
	sessionDir string
	session    sessions.Session
}

func newClaudeFixture(t *testing.T) *claudeFixture {
	t.Helper()
	home := t.TempDir()
	fixture := &claudeFixture{
		home:       home,
		cwd:        testCWD,
		sessionID:  testSessionID,
		projectDir: claude.EncodeProjectDir(testCWD),
	}
	projectPath := filepath.Join(home, "projects", fixture.projectDir)
	fixture.mainPath = filepath.Join(projectPath, fixture.sessionID+".jsonl")
	fixture.sessionDir = filepath.Join(projectPath, fixture.sessionID)

	main := strings.Join([]string{
		`{"type":"user","sessionId":"` + fixture.sessionID + `","cwd":"E:\\project\\AgentRepo","version":"2.1.316","message":{"role":"user","content":"sentinel-token"}}`,
		`{"type":"assistant","sessionId":"` + fixture.sessionID + `","cwd":"e:\\project\\AgentRepo","version":"2.1.316","message":{"role":"assistant","content":"received"}}`,
		"",
	}, "\n")
	// Mixed drive-letter case is a Windows identity rule.
	if runtime.GOOS != "windows" {
		main = strings.ReplaceAll(main, `e:\\project`, `E:\\project`)
	}
	writeTestFile(t, fixture.mainPath, main)

	subagent := strings.Join([]string{
		`{"type":"user","sessionId":"` + fixture.sessionID + `","cwd":"E:\\project\\AgentRepo","version":"2.1.316","message":{"role":"user","content":"sub"}}`,
		"",
	}, "\n")
	writeTestFile(t, filepath.Join(fixture.sessionDir, "subagents", "agent-abc.jsonl"), subagent)
	writeTestFile(t, filepath.Join(fixture.sessionDir, "subagents", "agent-abc.meta.json"),
		`{"agentType":"general-purpose","description":"explore","finished":true}`)
	writeTestFile(t, filepath.Join(fixture.sessionDir, "tool-results", "call-1.txt"),
		"historical output from E:\\project\\AgentRepo\n")

	fixture.session = sessions.Session{
		Key:   sessions.Key(claude.Agent, fixture.sessionID),
		ID:    fixture.sessionID,
		Agent: claude.Agent,
		CWD:   fixture.cwd,
		File:  fixture.mainPath,
		Home:  home,
	}
	return fixture
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// exportFixture runs Export against a fake CAS.
func exportFixture(t *testing.T, fixture *claudeFixture, cas *fakeCAS) agentstate.ExportResult {
	t.Helper()
	result, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func exportToStaged(t *testing.T, fixture *claudeFixture) (agentstate.ExportResult, agentstate.Staged) {
	t.Helper()
	cas := newFakeCAS(t)
	result := exportFixture(t, fixture, cas)
	staged, err := testStateEngine().Stage(context.Background(), result.Manifest, "", cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	return result, staged
}

func targetFor(t *testing.T, cwd string) agentstate.Target {
	t.Helper()
	home := t.TempDir()
	return agentstate.Target{
		Home:         home,
		CWD:          cwd,
		OS:           runtime.GOOS,
		AgentVersion: "2.1.316",
		AuthReady:    true,
		AuthMethod:   "oauth_token",
	}
}

func fileSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		snapshot[path] = hex.EncodeToString(sum[:]) + "|" + info.ModTime().UTC().Format(time.RFC3339Nano)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}
