package statetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	claude "agentrepo/internal/agents/claude"
	agentstate "agentrepo/internal/agentstate"
)

func TestExportBuildsManifestAndLeavesSourceUntouched(t *testing.T) {
	fixture := newClaudeFixture(t)
	// Neighbouring sessions and home files must never enter the package.
	writeTestFile(t, filepath.Join(fixture.home, "projects", fixture.projectDir, "ffffffff-1111-4222-8333-444455556666.jsonl"),
		`{"sessionId":"ffffffff-1111-4222-8333-444455556666","cwd":"E:\\project\\AgentRepo"}`+"\n")
	writeTestFile(t, filepath.Join(fixture.home, ".credentials.json"), `{"token":"secret"}`)
	writeTestFile(t, filepath.Join(fixture.home, "settings.json"), `{}`)

	before := fileSnapshot(t, fixture.home)
	cas := newFakeCAS(t)
	result := exportFixture(t, fixture, cas)
	after := fileSnapshot(t, fixture.home)

	if len(before) != len(after) {
		t.Fatalf("source tree changed: %d files before, %d after", len(before), len(after))
	}
	for path, want := range before {
		if got := after[path]; got != want {
			t.Fatalf("source file changed: %s", path)
		}
	}

	manifest := result.Manifest
	if manifest.NativeSessionID != testSessionID || manifest.SourceCWD != testCWD {
		t.Fatalf("manifest identity = %+v", manifest)
	}
	if manifest.SourceProjectDir != fixture.projectDir {
		t.Fatalf("project dir = %q", manifest.SourceProjectDir)
	}
	if manifest.CLIVersion != "2.1.316" || manifest.SourceOS == "" {
		t.Fatalf("manifest version/os = %+v", manifest)
	}
	if len(manifest.Files) != 4 {
		t.Fatalf("files = %+v", manifest.Files)
	}
	wantKinds := []string{agentstate.KindTranscript, agentstate.KindSubagentTranscript, agentstate.KindSubagentMeta, agentstate.KindToolResult}
	for i, want := range wantKinds {
		if manifest.Files[i].Kind != want {
			t.Fatalf("file %d kind = %s, want %s", i, manifest.Files[i].Kind, want)
		}
		if strings.Contains(manifest.Files[i].Path, "credentials") || strings.Contains(manifest.Files[i].Path, "settings") {
			t.Fatalf("home file leaked into package: %s", manifest.Files[i].Path)
		}
		if !strings.HasPrefix(manifest.Files[i].Path, "projects/"+fixture.projectDir+"/"+testSessionID) {
			t.Fatalf("file outside session subtree: %s", manifest.Files[i].Path)
		}
	}
	sum := sha256.Sum256(result.ManifestJSON)
	if hex.EncodeToString(sum[:]) != result.ManifestSHA256 {
		t.Fatal("manifest digest does not address the canonical bytes")
	}
	if len(cas.uploads) != len(manifest.Files)+1 || cas.uploads[len(cas.uploads)-1] != agentstate.KindManifest {
		t.Fatalf("upload order = %v; the manifest must be last", cas.uploads)
	}
}

func TestClassifyCompanion(t *testing.T) {
	cases := map[string]string{
		"subagents/agent-1.jsonl":     agentstate.KindSubagentTranscript,
		"subagents/agent-1.meta.json": agentstate.KindSubagentMeta,
		"tool-results/call-1.txt":     agentstate.KindToolResult,
		"tool-results/call-1.jsonl":   agentstate.KindToolResult,
		"subagents/notes.txt":         agentstate.KindCompanion,
		"other.jsonl":                 agentstate.KindCompanion,
	}
	for rel, want := range cases {
		if got := claude.ClassifyCompanion(rel); got != want {
			t.Errorf("classifyCompanion(%q) = %s, want %s", rel, got, want)
		}
	}
}

func TestExportExcludesCredentialShapedFiles(t *testing.T) {
	fixture := newClaudeFixture(t)
	writeTestFile(t, filepath.Join(fixture.sessionDir, ".credentials.json"), `{"token":"planted-secret"}`)
	writeTestFile(t, filepath.Join(fixture.sessionDir, "subagents", "settings.local.json"), `{"token":"planted-secret"}`)

	cas := newFakeCAS(t)
	result, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range result.Manifest.Files {
		lower := strings.ToLower(file.Path)
		if strings.Contains(lower, "credential") || strings.Contains(lower, "settings") {
			t.Fatalf("credential-shaped file packaged: %s", file.Path)
		}
	}
	if len(result.Warnings) != 2 {
		t.Fatalf("warnings = %v", result.Warnings)
	}
	entries, err := os.ReadDir(cas.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(readTestFile(t, filepath.Join(cas.dir, entry.Name())), "planted-secret") {
			t.Fatalf("credential contents reached the upload path: %s", entry.Name())
		}
	}
}

func TestExportRejectsForeignCWD(t *testing.T) {
	fixture := newClaudeFixture(t)
	file, err := os.OpenFile(fixture.mainPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"sessionId":"` + testSessionID + `","cwd":"E:\\project\\Other","version":"2.1.316"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	cas := newFakeCAS(t)
	if _, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload); !errors.Is(err, agentstate.ErrSessionMismatch) {
		t.Fatalf("error = %v", err)
	}
}

func TestExportRejectsTornFinalRecord(t *testing.T) {
	fixture := newClaudeFixture(t)
	file, err := os.OpenFile(fixture.mainPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"sessionId":"` + testSessionID + `","cwd":`); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	cas := newFakeCAS(t)
	if _, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload); !errors.Is(err, agentstate.ErrIncompleteTranscript) {
		t.Fatalf("error = %v", err)
	}
}

func TestExportRejectsForeignSession(t *testing.T) {
	fixture := newClaudeFixture(t)
	file, err := os.OpenFile(fixture.mainPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"sessionId":"ffffffff-1111-4222-8333-444455556666","cwd":"E:\\project\\AgentRepo"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	cas := newFakeCAS(t)
	if _, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload); !errors.Is(err, agentstate.ErrSessionMismatch) {
		t.Fatalf("error = %v", err)
	}
}

func TestExportRejectsUnsupportedVersion(t *testing.T) {
	fixture := newClaudeFixture(t)
	content := strings.ReplaceAll(readTestFile(t, fixture.mainPath), "2.1.316", "2.2.1")
	writeTestFile(t, fixture.mainPath, content)

	cas := newFakeCAS(t)
	if _, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload); !errors.Is(err, agentstate.ErrCLIVersionUnsupported) {
		t.Fatalf("error = %v", err)
	}
}

func TestExportRejectsSymlinkedCompanion(t *testing.T) {
	fixture := newClaudeFixture(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	writeTestFile(t, outside, "outside")
	link := filepath.Join(fixture.sessionDir, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	cas := newFakeCAS(t)
	if _, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload); !errors.Is(err, agentstate.ErrUnsafePath) {
		t.Fatalf("error = %v", err)
	}
}

func TestExportRejectsWrongUploadedDigest(t *testing.T) {
	fixture := newClaudeFixture(t)
	cas := newFakeCAS(t)
	cas.over = map[string]string{filepath.Base(fixture.mainPath): strings.Repeat("0", 64)}
	if _, err := testStateEngine().Export(context.Background(), fixture.session, cas.upload); err == nil {
		t.Fatal("a digest that does not match the bytes must fail")
	}
}

func TestExportRejectsManifestDigestMismatch(t *testing.T) {
	fixture := newClaudeFixture(t)
	cas := newFakeCAS(t)
	upload := func(ctx context.Context, path, kind string) (string, error) {
		if kind == agentstate.KindManifest {
			return strings.Repeat("f", 64), nil
		}
		return cas.upload(ctx, path, kind)
	}
	if _, err := testStateEngine().Export(context.Background(), fixture.session, upload); err == nil {
		t.Fatal("a manifest digest mismatch must fail")
	}
}

func TestExportDetectsSourceChangeDuringUpload(t *testing.T) {
	fixture := newClaudeFixture(t)
	cas := newFakeCAS(t)
	upload := func(ctx context.Context, path, kind string) (string, error) {
		digest, err := cas.upload(ctx, path, kind)
		if err == nil && path == fixture.mainPath {
			file, openErr := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			if openErr == nil {
				_, _ = file.WriteString(`{"sessionId":"` + testSessionID + `","cwd":"E:\\project\\AgentRepo"}` + "\n")
				_ = file.Close()
			}
		}
		return digest, err
	}
	if _, err := testStateEngine().Export(context.Background(), fixture.session, upload); !errors.Is(err, agentstate.ErrSourceChanged) {
		t.Fatalf("error = %v", err)
	}
}
