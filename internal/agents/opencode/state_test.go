package opencode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
)

func TestStateParseAuth(t *testing.T) {
	state := State{}

	readyOut := `[{"id":"anthropic","name":"Anthropic","connections":[{"type":"credential","token":"sk-secret-do-not-leak"}]},{"id":"openai","name":"OpenAI","connections":[{"type":"environment","name":"OPENAI_API_KEY"}]}]`
	status, err := state.ParseAuth(readyOut)
	if err != nil {
		t.Fatalf("ParseAuth ready error: %v", err)
	}
	if !status.Ready || status.Method != "anthropic,openai" {
		t.Fatalf("ready status = %+v, want Ready=true Method=anthropic,openai", status)
	}
	if strings.Contains(status.Detail, "sk-secret") || strings.Contains(status.Method, "sk-secret") {
		t.Fatalf("secret leaked in auth status: %+v", status)
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty_array", `[]`},
		{"empty_connections", `[{"id":"anthropic","connections":[]}]`},
		{"invalid_json", `{bad json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := state.ParseAuth(tc.raw)
			if err != nil {
				t.Fatalf("ParseAuth error: %v", err)
			}
			if got.Ready {
				t.Fatalf("got Ready=true, want false: %+v", got)
			}
		})
	}
}

func TestStateResolveHomeAndProbeEnv(t *testing.T) {
	state := State{}

	if got, err := state.ResolveHome("/custom/home"); err != nil || got != "/custom/home" {
		t.Fatalf("ResolveHome(explicit) = %q, %v", got, err)
	}

	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	if got, err := state.ResolveHome(""); err != nil || got != filepath.Join(xdg, "opencode") {
		t.Fatalf("ResolveHome(xdg) = %q, %v", got, err)
	}

	userHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	if got, err := state.ResolveHome(""); err != nil || got != filepath.Join(userHome, ".local", "share", "opencode") {
		t.Fatalf("ResolveHome(fallback) = %q, %v", got, err)
	}
}

func TestStateVersionRangeAndOpaqueSurface(t *testing.T) {
	state := State{}
	var iface any = state
	if _, ok := iface.(agentstate.OpaquePackageAdapter); !ok {
		t.Fatal("State must implement agentstate.OpaquePackageAdapter")
	}
	if _, ok := iface.(agentstate.PackageRestorer); ok {
		t.Fatal("State must NOT implement agentstate.PackageRestorer")
	}

	minV, maxV := state.VersionRange()
	if minV.String() != "2.3.0" || maxV.String() != "2.4.0" {
		t.Fatalf("VersionRange = (%s, %s), want (2.3.0, 2.4.0)", minV, maxV)
	}
	for _, sample := range []string{"0.0.0", "2.2.9", "2.4.0", "99.9.9"} {
		v, ok := state.ParseVersion(sample)
		if !ok {
			t.Fatalf("ParseVersion(%q) failed", sample)
		}
		if agentstate.VersionInRange(state, v) {
			t.Fatalf("VersionInRange(%s) = true, want false", sample)
		}
	}
	for _, sample := range []string{"2.3.0", "2.3.5"} {
		v, ok := state.ParseVersion(sample)
		if !ok {
			t.Fatalf("ParseVersion(%q) failed", sample)
		}
		if !agentstate.VersionInRange(state, v) {
			t.Fatalf("VersionInRange(%s) = false, want true", sample)
		}
	}

	if !state.ValidSessionID("ses_abc123") || state.ValidSessionID("11111111-1111-4111-8111-111111111111") {
		t.Fatal("State.ValidSessionID drifted")
	}
	if got := state.FileKinds(); !got[agentstate.KindOpaque] || len(got) != 1 {
		t.Fatalf("FileKinds = %+v, want {opaque-package: true}", got)
	}
	if err := state.ValidateData(nil); err != nil {
		t.Fatalf("ValidateData(nil) = %v, want nil", err)
	}
	if err := state.ValidateData(json.RawMessage(`{"x":1}`)); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("ValidateData(non-empty) = %v, want ErrInvalidManifest", err)
	}
	if err := state.ValidateTarget(agentstate.Manifest{}, agentstate.Target{}); err != nil {
		t.Fatalf("ValidateTarget = %v, want nil", err)
	}
	home := t.TempDir()
	if root, err := state.TargetRoot(home, "/repo"); err != nil || root != home {
		t.Fatalf("TargetRoot = (%q, %v), want (%q, nil)", root, err, home)
	}

	ctx := context.Background()
	ses := sessions.Session{Agent: Agent, ID: "ses_abc123", Home: home}
	layout := agentstate.Layout{Home: ses.Home, SessionID: ses.ID}
	checks := []struct {
		name string
		err  error
	}{
		{"Layout", func() error { _, err := state.Layout(ses); return err }()},
		{"Collect", func() error { _, _, err := state.Collect(layout); return err }()},
		{"RecordInfo", func() error { _, err := state.RecordInfo([]byte("{}")); return err }()},
		{"SourceCWD", func() error { _, err := state.SourceCWD(nil, layout, "windows"); return err }()},
		{"EncodeData", func() error { _, err := state.EncodeData(ctx, ses, layout, nil); return err }()},
		{"TargetRel", func() error { _, err := state.TargetRel(agentstate.Manifest{}, "x", ses.Home); return err }()},
		{"Rewrite", func() error { _, err := state.Rewrite(ctx, nil, nil, agentstate.RewriteOptions{}); return err }()},
		{"DiscoverAttachments", func() error { _, err := state.DiscoverAttachments(ctx, layout, nil); return err }()},
		{"SourceCWDWithAttachments", func() error { _, err := state.SourceCWDWithAttachments(nil, layout, "windows", nil); return err }()},
	}
	for _, check := range checks {
		if !errors.Is(check.err, agentstate.ErrUnsupported) {
			t.Errorf("%s error = %v, want errors.Is(ErrUnsupported)", check.name, check.err)
		}
	}
}

type fakeStateRunner struct {
	version     string
	versionErr  error
	exports     map[string]map[string][]byte // home -> path -> response
	exportErrs  map[string]map[string]error
	onImport    func(home, filePath, directory string) ([]byte, error)
	importCalls int
	lastImport  struct {
		home, file, dir string
		payload         []byte
	}
}

func (f *fakeStateRunner) API(_ context.Context, home, method, path string) ([]byte, error) {
	if method != "GET" {
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	if f.exportErrs != nil && f.exportErrs[home] != nil {
		if err, ok := f.exportErrs[home][path]; ok {
			return nil, err
		}
	}
	if f.exports != nil && f.exports[home] != nil {
		if raw, ok := f.exports[home][path]; ok {
			return raw, nil
		}
	}
	return nil, errors.New("HTTP 404 Not Found")
}

func (f *fakeStateRunner) Version(_ context.Context, _ string) (string, error) {
	if f.versionErr != nil {
		return "", f.versionErr
	}
	return f.version, nil
}

func (f *fakeStateRunner) ImportSession(_ context.Context, home, filePath, directory string) ([]byte, error) {
	f.importCalls++
	raw, _ := os.ReadFile(filePath)
	f.lastImport = struct {
		home, file, dir string
		payload         []byte
	}{home: home, file: filePath, dir: directory, payload: raw}
	if f.onImport != nil {
		return f.onImport(home, filePath, directory)
	}
	return nil, errors.New("import handler not configured")
}

func makeMemoryCAS(t *testing.T) (agentstate.UploadFunc, agentstate.FetchFunc, map[string][]byte, *[]struct{ kind, digest string }) {
	t.Helper()
	blobs := map[string][]byte{}
	var order []struct{ kind, digest string }
	upload := func(_ context.Context, path, kind string) (string, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])
		blobs[digest] = raw
		order = append(order, struct{ kind, digest string }{kind: kind, digest: digest})
		return digest, nil
	}
	download := func(_ context.Context, digest, dst string) error {
		raw, ok := blobs[digest]
		if !ok {
			return fmt.Errorf("missing blob %s", digest)
		}
		return os.WriteFile(dst, raw, 0600)
	}
	return upload, download, blobs, &order
}

func TestStateExportPackage(t *testing.T) {
	sourceHome := t.TempDir()
	sessionID := "ses_export01"
	apiPath := "/api/experimental/session/" + sessionID + "/export"
	prettyEnvelope := `{
  "data": {
    "info": {
      "id": "ses_export01",
      "title": "Test Session",
      "time": { "created": 1000, "updated": 2000 },
      "location": { "directory": "/src/repo" },
      "extraInfo": { "nested": true }
    },
    "messages": [
      { "id": "msg_1", "role": "user", "parts": [{ "type": "text", "text": "hello" }] }
    ],
    "extraTop": "preserved"
  }
}`
	runner := &fakeStateRunner{
		version: "opencode 2.3.0\n",
		exports: map[string]map[string][]byte{
			sourceHome: {apiPath: []byte(prettyEnvelope)},
		},
	}
	fixedNow := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	state := State{Runner: runner, Now: func() time.Time { return fixedNow }}

	upload, _, blobs, order := makeMemoryCAS(t)
	res, err := state.ExportPackage(context.Background(), sessions.Session{
		Agent: Agent,
		ID:    sessionID,
		Home:  sourceHome,
		CWD:   "/stale/cwd",
	}, upload)
	if err != nil {
		t.Fatalf("ExportPackage error: %v", err)
	}

	if len(*order) != 2 {
		t.Fatalf("upload count = %d, want 2", len(*order))
	}
	if (*order)[0].kind != agentstate.KindOpaque || (*order)[1].kind != agentstate.KindManifest {
		t.Fatalf("upload order kinds = %+v, want [opaque-package, session-manifest]", *order)
	}

	payload := blobs[(*order)[0].digest]
	if bytes.Contains(payload, []byte(`"data"`)) && !bytes.Contains(payload, []byte(`"info"`)) {
		t.Fatalf("payload looks wrapped in outer envelope: %s", payload)
	}
	var decoded ExportData
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if decoded.Info.ID != sessionID || !bytes.Contains(payload, []byte(`"extraTop":"preserved"`)) {
		t.Fatalf("payload missing id or unknown field: %s", payload)
	}
	if bytes.Contains(payload, []byte("\n")) {
		t.Fatalf("payload is not compact JSON: %s", payload)
	}

	m := res.Manifest
	if m.Format != agentstate.ManifestFormat || m.Agent != Agent || m.NativeSessionID != sessionID ||
		m.SessionKey != sessions.Key(Agent, sessionID) || m.SourceOS != runtime.GOOS ||
		m.SourceCWD != "/src/repo" || m.CLIVersion != "2.3.0" {
		t.Fatalf("unexpected manifest fields: %+v", m)
	}
	if len(m.Files) != 1 || m.Files[0].Path != "package.json" || m.Files[0].Kind != agentstate.KindOpaque ||
		m.Files[0].SHA256 != (*order)[0].digest {
		t.Fatalf("unexpected manifest files: %+v", m.Files)
	}
	if res.ManifestSHA256 != (*order)[1].digest {
		t.Fatalf("ManifestSHA256 = %q, want %q", res.ManifestSHA256, (*order)[1].digest)
	}
}

func TestStateEngineRoundTripAndIdempotentRetry(t *testing.T) {
	ctx := context.Background()
	sourceHome := t.TempDir()
	targetHome := t.TempDir()
	targetCWD := t.TempDir()
	resolvedCWD, err := filepath.EvalSymlinks(targetCWD)
	if err != nil {
		resolvedCWD = targetCWD
	}
	sessionID := "ses_roundtrip1"
	apiPath := "/api/experimental/session/" + sessionID + "/export"
	sourceEnvelope := `{"data":{"info":{"id":"ses_roundtrip1","title":"Round Trip","time":{"created":10,"updated":20},"location":{"directory":"/src/work"}},"messages":[{"id":"m1","role":"user","parts":[{"type":"text","text":"hi"}]}]}}`

	var importedBody []byte
	runner := &fakeStateRunner{
		version: "2.3.0",
		exports: map[string]map[string][]byte{
			sourceHome: {apiPath: []byte(sourceEnvelope)},
			targetHome: {},
		},
	}
	runner.onImport = func(home, filePath, directory string) ([]byte, error) {
		rel, err := filepath.Rel(targetHome, filePath)
		if err != nil || strings.HasPrefix(rel, "..") {
			t.Errorf("temp file %q is outside targetHome %q", filePath, targetHome)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(filePath)
			if err != nil {
				t.Errorf("stat temp file: %v", err)
			} else if info.Mode().Perm() != 0600 {
				t.Errorf("temp file perm = %v, want 0600", info.Mode().Perm())
			}
		}
		importedBody, err = os.ReadFile(filePath)
		if err != nil {
			t.Errorf("read temp file: %v", err)
		}
		if directory != resolvedCWD {
			t.Errorf("import directory = %q, want %q", directory, resolvedCWD)
		}
		// Simulate OpenCode storing session with target directory & reformatted JSON.
		runner.exports[targetHome][apiPath] = []byte(`{"data":{"info":{"id":"ses_roundtrip1","title":"Round Trip","time":{"created":10,"updated":99},"location":{"directory":"` + filepath.ToSlash(resolvedCWD) + `"}},"messages":[{"parts":[{"text":"hi","type":"text"}],"id":"m1","role":"user"}]}}`)
		return []byte("Imported session: ses_roundtrip1\n"), nil
	}

	adapter := State{Runner: runner}
	engine := agentstate.New(adapter)
	upload, download, _, _ := makeMemoryCAS(t)

	exp, err := engine.Export(ctx, sessions.Session{Agent: Agent, ID: sessionID, Home: sourceHome}, upload)
	if err != nil {
		t.Fatalf("engine.Export error: %v", err)
	}
	staged, err := engine.Stage(ctx, exp.Manifest, t.TempDir(), download)
	if err != nil {
		t.Fatalf("engine.Stage error: %v", err)
	}
	target := agentstate.Target{
		Home:         targetHome,
		CWD:          targetCWD,
		OS:           runtime.GOOS,
		AgentVersion: "2.3.0",
		AuthReady:    true,
		AuthMethod:   "openai",
	}
	plan, err := engine.PlanRestore(exp.Manifest, staged, target)
	if err != nil {
		t.Fatalf("engine.PlanRestore error: %v", err)
	}
	if err := engine.ApplyRestore(ctx, plan); err != nil {
		t.Fatalf("first engine.ApplyRestore error: %v", err)
	}
	if runner.importCalls != 1 {
		t.Fatalf("importCalls = %d, want 1", runner.importCalls)
	}
	if !bytes.Contains(importedBody, []byte(`"info":{"id":"ses_roundtrip1"`)) {
		t.Fatalf("unexpected imported payload: %s", importedBody)
	}
	if entries, err := os.ReadDir(targetHome); err != nil || len(entries) != 0 {
		t.Fatalf("temp files leaked in targetHome: entries=%v err=%v", entries, err)
	}

	// Idempotent retry: existing session has same info.id + messages, even with updated directory/time.
	if err := engine.ApplyRestore(ctx, plan); err != nil {
		t.Fatalf("idempotent retry ApplyRestore error: %v", err)
	}
	if runner.importCalls != 1 {
		t.Fatalf("idempotent retry should skip import, got importCalls=%d", runner.importCalls)
	}
}

func TestStateRestoreConflictAndImportFailure(t *testing.T) {
	ctx := context.Background()
	sourceHome := t.TempDir()
	targetHome := t.TempDir()
	targetCWD := t.TempDir()
	sessionID := "ses_conflict01"
	apiPath := "/api/experimental/session/" + sessionID + "/export"
	sourceEnvelope := `{"data":{"info":{"id":"ses_conflict01","time":{"created":1,"updated":2},"location":{"directory":"/src"}},"messages":[{"id":"m1","role":"user"}]}}`

	t.Run("conflict_never_overwrites", func(t *testing.T) {
		runner := &fakeStateRunner{
			version: "2.3.0",
			exports: map[string]map[string][]byte{
				sourceHome: {apiPath: []byte(sourceEnvelope)},
				targetHome: {apiPath: []byte(`{"data":{"info":{"id":"ses_conflict01","time":{"created":1,"updated":2},"location":{"directory":"/other"}},"messages":[{"id":"m1","role":"assistant"}]}}`)},
			},
		}
		engine := agentstate.New(State{Runner: runner})
		upload, download, _, _ := makeMemoryCAS(t)
		exp, err := engine.Export(ctx, sessions.Session{Agent: Agent, ID: sessionID, Home: sourceHome}, upload)
		if err != nil {
			t.Fatal(err)
		}
		staged, err := engine.Stage(ctx, exp.Manifest, t.TempDir(), download)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := engine.PlanRestore(exp.Manifest, staged, agentstate.Target{
			Home: targetHome, CWD: targetCWD, OS: runtime.GOOS,
			AgentVersion: "2.3.0", AuthReady: true, AuthMethod: "openai",
		})
		if err != nil {
			t.Fatal(err)
		}
		err = engine.ApplyRestore(ctx, plan)
		if !errors.Is(err, agentstate.ErrInvalidManifest) || !strings.Contains(err.Error(), "目标设备已存在同名会话且内容不同") {
			t.Fatalf("got err = %v, want conflict manifest error", err)
		}
		if runner.importCalls != 0 {
			t.Fatalf("importCalls = %d, want 0", runner.importCalls)
		}
	})

	t.Run("import_cli_failure_cleans_temp_file", func(t *testing.T) {
		failHome := t.TempDir()
		runner := &fakeStateRunner{
			version: "2.3.0",
			exports: map[string]map[string][]byte{
				sourceHome: {apiPath: []byte(sourceEnvelope)},
				failHome:   {},
			},
			onImport: func(string, string, string) ([]byte, error) {
				return nil, errors.New("OpenCode CLI 执行失败：exit status 1：database is locked")
			},
		}
		engine := agentstate.New(State{Runner: runner})
		upload, download, _, _ := makeMemoryCAS(t)
		exp, err := engine.Export(ctx, sessions.Session{Agent: Agent, ID: sessionID, Home: sourceHome}, upload)
		if err != nil {
			t.Fatal(err)
		}
		staged, err := engine.Stage(ctx, exp.Manifest, t.TempDir(), download)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := engine.PlanRestore(exp.Manifest, staged, agentstate.Target{
			Home: failHome, CWD: targetCWD, OS: runtime.GOOS,
			AgentVersion: "2.3.0", AuthReady: true, AuthMethod: "openai",
		})
		if err != nil {
			t.Fatal(err)
		}
		err = engine.ApplyRestore(ctx, plan)
		if err == nil || !strings.Contains(err.Error(), "OpenCode CLI") || !strings.Contains(err.Error(), "database is locked") {
			t.Fatalf("got err = %v, want CLI error with stderr", err)
		}
		if entries, err := os.ReadDir(failHome); err != nil || len(entries) != 0 {
			t.Fatalf("temp file left in failHome after CLI failure: entries=%v err=%v", entries, err)
		}
	})
}

func TestStateTitlelessSessionAndVersionGate(t *testing.T) {
	ctx := context.Background()
	sourceHome := t.TempDir()
	targetHome := t.TempDir()
	targetCWD := t.TempDir()
	sessionID := "ses_notitle01"
	apiPath := "/api/experimental/session/" + sessionID + "/export"
	noTitleEnvelope := `{"data":{"info":{"id":"ses_notitle01","time":{"created":5,"updated":6},"location":{"directory":"/src/notitle"}},"messages":[{"id":"m1","role":"user"}]}}`

	runner := &fakeStateRunner{
		version: "2.3.0",
		exports: map[string]map[string][]byte{
			sourceHome: {apiPath: []byte(noTitleEnvelope)},
			targetHome: {},
		},
		onImport: func(string, string, string) ([]byte, error) {
			return []byte("Imported session: ses_notitle01\n"), nil
		},
	}
	engine := agentstate.New(State{Runner: runner})
	upload, download, _, _ := makeMemoryCAS(t)
	exp, err := engine.Export(ctx, sessions.Session{Agent: Agent, ID: sessionID, Home: sourceHome}, upload)
	if err != nil {
		t.Fatalf("titleless Export error: %v", err)
	}
	staged, err := engine.Stage(ctx, exp.Manifest, t.TempDir(), download)
	if err != nil {
		t.Fatalf("titleless Stage error: %v", err)
	}

	// Target version < 2.3.0 must block PlanRestore with ErrCLIVersionIncompatible.
	oldTarget := agentstate.Target{
		Home: targetHome, CWD: targetCWD, OS: runtime.GOOS,
		AgentVersion: "2.2.9", AuthReady: true, AuthMethod: "openai",
	}
	if _, err := engine.PlanRestore(exp.Manifest, staged, oldTarget); !errors.Is(err, agentstate.ErrCLIVersionIncompatible) {
		t.Fatalf("PlanRestore with version 2.2.9 got %v, want ErrCLIVersionIncompatible", err)
	}

	// Target version == 2.3.0 passes PlanRestore and ApplyRestore.
	okTarget := oldTarget
	okTarget.AgentVersion = "2.3.0"
	plan, err := engine.PlanRestore(exp.Manifest, staged, okTarget)
	if err != nil {
		t.Fatalf("PlanRestore with version 2.3.0 error: %v", err)
	}
	if err := engine.ApplyRestore(ctx, plan); err != nil {
		t.Fatalf("titleless ApplyRestore error: %v", err)
	}
}
