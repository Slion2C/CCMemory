// Real cross-machine probe. It is skipped unless AGENTREPO_REAL_STATE_PROBE=1
// and the per-stage variables are set; see docs/m1.1/state-package-probe.md.
//
// The two stages run on different machines: export on the source (Windows),
// restore on the target (WSL Ubuntu). This file never launches an Agent: the
// restore stage only plans and applies native state, then prints the resume
// command for a human to run.
package agentstate_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/local"
	"agentrepo/internal/service/agentstate"
	"agentrepo/internal/service/runner"
)

func requireRealProbe(t *testing.T) {
	t.Helper()
	if os.Getenv("AGENTREPO_REAL_STATE_PROBE") != "1" {
		t.Skip("set AGENTREPO_REAL_STATE_PROBE=1 to run the real cross-machine probe")
	}
}

func TestRealStateProbeExport(t *testing.T) {
	requireRealProbe(t)
	home := os.Getenv("AGENTREPO_PROBE_CLAUDE_HOME")
	sessionID := os.Getenv("AGENTREPO_PROBE_SESSION_ID")
	outDir := os.Getenv("AGENTREPO_PROBE_PACKAGE_DIR")
	if home == "" || sessionID == "" || outDir == "" {
		t.Skip("set AGENTREPO_PROBE_CLAUDE_HOME, _SESSION_ID and _PACKAGE_DIR")
	}

	matches, err := filepath.Glob(filepath.Join(home, "projects", "*", sessionID+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("found %d native transcripts for %s, want exactly one", len(matches), sessionID)
	}
	session := model.Session{
		Key:   local.Key(agentstate.Agent, sessionID),
		ID:    sessionID,
		Agent: agentstate.Agent,
		File:  matches[0],
		Home:  home,
	}

	upload := probeUploader(t)
	result, err := agentstate.Export(context.Background(), session, upload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "manifest.json"), result.ManifestJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "manifest.sha256"), []byte(result.ManifestSHA256+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evidence := map[string]any{
		"stage":            "export",
		"os":               runtime.GOOS,
		"nativeSessionId":  result.Manifest.NativeSessionID,
		"sourceCwd":        result.Manifest.SourceCWD,
		"sourceProjectDir": result.Manifest.SourceProjectDir,
		"cliVersion":       result.Manifest.CLIVersion,
		"manifestSha256":   result.ManifestSHA256,
		"fileCount":        len(result.Manifest.Files),
		"warnings":         result.Warnings,
	}
	if target, err := agentstate.ProbeTarget(context.Background(), os.Getenv("AGENTREPO_PROBE_CLAUDE_BIN"), home); err == nil {
		evidence["claudeVersion"] = target.AgentVersion
		evidence["authReady"] = target.AuthReady
		evidence["authMethod"] = target.AuthMethod
	}
	writeProbeJSON(t, filepath.Join(outDir, "evidence.json"), evidence)
}

func TestRealStateProbeRestore(t *testing.T) {
	requireRealProbe(t)
	manifestPath := os.Getenv("AGENTREPO_PROBE_MANIFEST")
	targetCWD := os.Getenv("AGENTREPO_PROBE_TARGET_CWD")
	if manifestPath == "" || targetCWD == "" {
		t.Skip("set AGENTREPO_PROBE_MANIFEST and AGENTREPO_PROBE_TARGET_CWD")
	}
	bin := os.Getenv("AGENTREPO_PROBE_CLAUDE_BIN")
	if bin == "" {
		bin = "claude"
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := agentstate.ReadManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if want, err := os.ReadFile(filepath.Join(filepath.Dir(manifestPath), "manifest.sha256")); err == nil {
		got := sha256.Sum256(data)
		if hex.EncodeToString(got[:]) != strings.TrimSpace(string(want)) {
			t.Fatal("manifest bytes do not match manifest.sha256")
		}
	}

	ctx := context.Background()
	staged, err := agentstate.Stage(ctx, manifest, t.TempDir(), probeFetcher(t))
	if err != nil {
		t.Fatal(err)
	}
	target, err := agentstate.ProbeTarget(ctx, bin, os.Getenv("AGENTREPO_PROBE_TARGET_HOME"))
	if err != nil {
		t.Fatal(err)
	}
	target.CWD = targetCWD
	plan, err := agentstate.PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := agentstate.ApplyRestore(ctx, plan); err != nil {
		t.Fatal(err)
	}

	for _, file := range plan.Files {
		if _, err := os.Stat(file.Dst); err != nil {
			t.Fatalf("%s missing after apply: %v", file.Logical, err)
		}
	}
	mainPath := filepath.Join(plan.ProjectDir, manifest.NativeSessionID+".jsonl")
	evidence := map[string]any{
		"stage":          "restore",
		"os":             runtime.GOOS,
		"manifestSha256": fmt.Sprintf("%x", sha256.Sum256(data)),
		"targetCwd":      plan.Target.CWD,
		"projectDir":     plan.ProjectDir,
		"claudeVersion":  target.AgentVersion,
		"authReady":      target.AuthReady,
		"authMethod":     target.AuthMethod,
		"files":          len(plan.Files),
	}
	writeProbeJSON(t, filepath.Join(filepath.Dir(manifestPath), "restore-evidence.json"), evidence)
	t.Logf("restored %d files; resume with:\n  cd %s && claude --resume %s",
		len(plan.Files), plan.Target.CWD, manifest.NativeSessionID)
	if _, err := os.Stat(mainPath); err != nil {
		t.Fatalf("main transcript missing: %v", err)
	}
}

// probeUploader stores objects either in a shared filesystem CAS or in the
// local hub. SessionKey stays empty: the current hub only accepts a key for a
// session it already knows (#21).
func probeUploader(t *testing.T) agentstate.UploadFunc {
	t.Helper()
	if objects := os.Getenv("AGENTREPO_PROBE_OBJECTS_DIR"); objects != "" {
		return func(ctx context.Context, path, kind string) (string, error) {
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			sum := sha256.Sum256(data)
			digest := hex.EncodeToString(sum[:])
			dest := filepath.Join(objects, digest[:2], digest)
			if _, err := os.Stat(dest); err == nil {
				return digest, nil
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return "", err
			}
			return digest, os.WriteFile(dest, data, 0o600)
		}
	}
	if hubURL := os.Getenv("AGENTREPO_PROBE_HUB_URL"); hubURL != "" {
		client := &runner.BlobClient{HubURL: hubURL, Token: os.Getenv("AGENTREPO_PROBE_HUB_TOKEN")}
		return func(ctx context.Context, path, kind string) (string, error) {
			return client.Upload(ctx, path, runner.BlobMeta{
				Project: os.Getenv("AGENTREPO_PROBE_PROJECT"),
				Kind:    kind,
			})
		}
	}
	t.Skip("set AGENTREPO_PROBE_OBJECTS_DIR or AGENTREPO_PROBE_HUB_URL")
	return nil
}

func probeFetcher(t *testing.T) agentstate.FetchFunc {
	t.Helper()
	if objects := os.Getenv("AGENTREPO_PROBE_OBJECTS_DIR"); objects != "" {
		return func(ctx context.Context, digest, dest string) error {
			data, err := os.ReadFile(filepath.Join(objects, digest[:2], digest))
			if err != nil {
				return err
			}
			return os.WriteFile(dest, data, 0o600)
		}
	}
	if hubURL := os.Getenv("AGENTREPO_PROBE_HUB_URL"); hubURL != "" {
		client := &runner.BlobClient{HubURL: hubURL, Token: os.Getenv("AGENTREPO_PROBE_HUB_TOKEN")}
		return client.Download
	}
	t.Skip("set AGENTREPO_PROBE_OBJECTS_DIR or AGENTREPO_PROBE_HUB_URL")
	return nil
}

func writeProbeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}
