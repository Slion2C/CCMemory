package agy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

type stubRunner struct {
	version string
	models  string
}

func (r stubRunner) Version(context.Context, string) (string, error) { return r.version, nil }
func (r stubRunner) Models(context.Context, string) (string, error)  { return r.models, nil }

func TestStateParseVersionAndAuth(t *testing.T) {
	st := State{}
	v, ok := st.ParseVersion("1.5.9\n")
	if !ok || v.String() != "1.5.9" {
		t.Fatalf("ParseVersion = %v, %v", v, ok)
	}
	if !agentstate.VersionInRange(st, v) {
		t.Fatalf("1.5.9 should be in range")
	}
	if agentstate.VersionInRange(st, agentstate.MustParseVersion("1.6.0")) {
		t.Fatalf("1.6.0 should be out of range")
	}

	ready, err := st.ParseAuth("Fetching available models...\ngemini-4-hydrogen-high\tGemini 4 Hydrogen (High)\n")
	if err != nil || !ready.Ready {
		t.Fatalf("ParseAuth(ready) = %+v, %v", ready, err)
	}
	notReady, err := st.ParseAuth("Fetching available models...\n")
	if err != nil || notReady.Ready {
		t.Fatalf("ParseAuth(empty) = %+v, %v", notReady, err)
	}
}

func TestStateExportRenderAndRestoreAcrossCWD(t *testing.T) {
	srcHome := canonicalAgentDir(t, t.TempDir())
	dstHome := canonicalAgentDir(t, t.TempDir())
	srcCWD := canonicalAgentDir(t, filepath.Join(t.TempDir(), "repo-alpha"))
	dstCWD := canonicalAgentDir(t, filepath.Join(t.TempDir(), "repo-beta"))
	if err := os.MkdirAll(srcCWD, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstCWD, 0o700); err != nil {
		t.Fatal(err)
	}

	id := "55555555-5555-4555-8555-555555555555"
	createTestConversationDB(t, srcHome, id, srcCWD)
	writeTestNativeTranscript(t, srcHome, id, []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-19T11:00:00Z","content":"<USER_REQUEST>\nHello agy\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-19T11:00:01Z","content":"Hi there"}`,
	})

	adapter := State{Runner: stubRunner{version: "1.5.9", models: "gemini-4\tGemini 4"}}
	engine := agentstate.New(adapter)

	casDir := t.TempDir()
	upload := func(_ context.Context, path, _ string) (string, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		if err := os.WriteFile(filepath.Join(casDir, digest), data, 0o600); err != nil {
			return "", err
		}
		return digest, nil
	}

	res, err := engine.Export(context.Background(), sessions.Session{
		ID:    id,
		Agent: Agent,
		Home:  srcHome,
		CWD:   srcCWD,
		Title: "Test Export",
	}, upload)
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	if res.Manifest.SourceCWD != srcCWD {
		t.Fatalf("SourceCWD = %q, want %q", res.Manifest.SourceCWD, srcCWD)
	}

	// RenderPackage from frozen opaque object must yield the derived stream.
	pkgBytes, err := os.ReadFile(filepath.Join(casDir, res.Manifest.Files[0].SHA256))
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := (Transcript{}).RenderPackage(pkgBytes)
	if err != nil || len(rendered) != 3 {
		t.Fatalf("RenderPackage = %d lines, err=%v", len(rendered), err)
	}

	// Stage and restore to dstHome with dstCWD.
	stageDir := t.TempDir()
	staged, err := engine.Stage(context.Background(), res.Manifest, stageDir, func(_ context.Context, digest, dst string) error {
		data, err := os.ReadFile(filepath.Join(casDir, digest))
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600)
	})
	if err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	target := agentstate.Target{
		Home:         dstHome,
		CWD:          dstCWD,
		OS:           runtime.GOOS,
		AgentVersion: "1.5.9",
		AuthReady:    true,
	}
	plan, err := engine.PlanRestore(res.Manifest, staged, target)
	if err != nil {
		t.Fatalf("PlanRestore failed: %v", err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatalf("ApplyRestore failed: %v", err)
	}

	// Restored DB must point to dstCWD, and brain transcript must exist.
	restoredDB := nativeConversationDBPath(dstHome, id)
	wsURI, cascadeID, err := readConversationMetadata(restoredDB)
	if err != nil {
		t.Fatalf("readConversationMetadata failed: %v", err)
	}
	if cascadeID != id {
		t.Fatalf("cascadeID = %q, want %q", cascadeID, id)
	}
	if gotCWD := fileURIToPath(wsURI); gotCWD != dstCWD {
		t.Fatalf("restored CWD = %q (uri=%q), want %q", gotCWD, wsURI, dstCWD)
	}
	if !fileExistsRegular(nativeTranscriptPath(dstHome, id)) {
		t.Fatalf("restored native transcript missing")
	}

	// Idempotent re-apply must succeed.
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatalf("idempotent ApplyRestore failed: %v", err)
	}

	// Conflicting target DB must be refused without overwriting.
	db, err := sql.Open("sqlite", filepath.ToSlash(restoredDB))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO steps VALUES (1, 15, 3, X'080f')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if err := engine.ApplyRestore(context.Background(), plan); err == nil {
		t.Fatalf("expected conflict error when target DB differs")
	}
}

func TestPrepareDerivedMatchesRenderPackageWithoutSummary(t *testing.T) {
	home := t.TempDir()
	derivedDir := t.TempDir()
	casDir := t.TempDir()
	id := "66666666-6666-4666-8666-666666666666"
	srcCWD := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(srcCWD, 0o755); err != nil {
		t.Fatal(err)
	}
	createTestConversationDB(t, home, id, srcCWD)
	writeTestNativeTranscript(t, home, id, []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-19T11:00:00Z","content":"<USER_REQUEST>\nHello agy\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-19T11:00:05Z","content":"Hi there"}`,
	})

	tr := Transcript{}
	if _, err := tr.Materialize(context.Background(), home, derivedDir); err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	derivedFile := filepath.Join(derivedDir, id+".jsonl")
	st, err := os.Stat(derivedFile)
	if err != nil {
		t.Fatal(err)
	}
	info, _, err := tr.Inspect(derivedFile, st.Size())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	state := State{Runner: stubRunner{version: "1.5.9", models: "gemini\tGemini\n"}}
	res, err := state.ExportPackage(context.Background(), sessions.Session{
		ID:    id,
		Key:   sessions.Key(Agent, id),
		Agent: Agent,
		Home:  home,
		CWD:   info.CWD,
		Title: info.Title,
	}, func(_ context.Context, src, _ string) (string, error) {
		data, err := os.ReadFile(src)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		return digest, os.WriteFile(filepath.Join(casDir, digest), data, 0o600)
	})
	if err != nil {
		t.Fatalf("ExportPackage: %v", err)
	}
	pkgBytes, err := os.ReadFile(filepath.Join(casDir, res.Manifest.Files[0].SHA256))
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := tr.RenderPackage(pkgBytes)
	if err != nil {
		t.Fatalf("RenderPackage: %v", err)
	}
	var got bytes.Buffer
	for _, line := range rendered {
		got.Write(line)
		got.WriteByte('\n')
	}
	want, err := os.ReadFile(derivedFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("rendered package diverges from derived file:\nrendered:\n%s\nderived:\n%s", got.Bytes(), want)
	}
}

func TestRestorePackageRewritesCWDWhenReplacingExisting(t *testing.T) {
	home := t.TempDir()
	casDir := t.TempDir()
	id := "77777777-7777-4777-8777-777777777777"
	srcCWD := canonicalAgentDir(t, filepath.Join(t.TempDir(), "src-repo"))
	dstCWD := canonicalAgentDir(t, filepath.Join(t.TempDir(), "dst-repo"))

	createTestConversationDB(t, home, id, srcCWD)
	writeTestNativeTranscript(t, home, id, []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-09T14:00:00Z","content":"hello"}`,
	})

	state := State{Runner: stubRunner{version: "1.5.27", models: "gemini\tGemini\n"}}
	res, err := state.ExportPackage(context.Background(), sessions.Session{
		ID:    id,
		Key:   sessions.Key(Agent, id),
		Agent: Agent,
		Home:  home,
		CWD:   srcCWD,
		Title: "hello",
	}, func(_ context.Context, src, _ string) (string, error) {
		data, err := os.ReadFile(src)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		return digest, os.WriteFile(filepath.Join(casDir, digest), data, 0o600)
	})
	if err != nil {
		t.Fatalf("ExportPackage: %v", err)
	}
	pkgPath := filepath.Join(casDir, res.Manifest.Files[0].SHA256)
	staged := agentstate.Staged{
		Root:  casDir,
		Files: map[string]string{packageLogicalPath: pkgPath},
	}

	// Same steps + different target CWD must not be treated as identical when ReplaceExisting is false.
	if err := state.RestorePackage(context.Background(), staged, agentstate.Target{
		Home: home,
		CWD:  dstCWD,
	}); err == nil {
		t.Fatal("RestorePackage with different CWD and ReplaceExisting=false succeeded, want collision error")
	}

	// With ReplaceExisting=true, the DB workspace URI is updated to dstCWD.
	if err := state.RestorePackage(context.Background(), staged, agentstate.Target{
		Home:            home,
		CWD:             dstCWD,
		ReplaceExisting: true,
	}); err != nil {
		t.Fatalf("RestorePackage(ReplaceExisting=true): %v", err)
	}
	gotURI, _, err := readConversationMetadata(nativeConversationDBPath(home, id))
	if err != nil {
		t.Fatalf("readConversationMetadata: %v", err)
	}
	if got := fileURIToPath(gotURI); filepath.Clean(got) != filepath.Clean(dstCWD) {
		t.Fatalf("restored CWD = %q, want %q", got, dstCWD)
	}
}

// canonicalAgentDir creates a directory and resolves the short 8.3 path some
// Windows CI temp directories use, so restored and expected paths compare equal.
func canonicalAgentDir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}
