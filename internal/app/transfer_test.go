package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/opencode"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
)

func TestTransferPreparationOpenCodeProbeAndVersionGate(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("transferPreparation requires Windows")
	}
	ctx := context.Background()
	dir := t.TempDir()
	fakeSource := filepath.Join(dir, "fake_opencode.go")
	fakeBin := filepath.Join(dir, "opencode.exe")
	source := `package main
import (
	"fmt"
	"os"
	"strings"
)
func main() {
	args := strings.Join(os.Args[1:], " ")
	if strings.Contains(args, "--version") {
		fmt.Println(os.Getenv("FAKE_OPENCODE_VERSION"))
		return
	}
	if args == "auth list --format json" {
		fmt.Println(` + "`" + `[{"id":"openai","connections":[{"type":"credential","token":"sk-fake"}]}]` + "`" + `)
		return
	}
	os.Exit(2)
}
`
	if err := os.WriteFile(fakeSource, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", fakeBin, fakeSource).CombinedOutput(); err != nil {
		t.Fatalf("build fake opencode binary: %v\n%s", err, out)
	}

	targetCWD := repoFixture(t, "https://host/org/relay")
	ws := gitmeta.ProbeDirectory(ctx, "dev-target", targetCWD)
	if err := sessions.CheckTransferWorkspace(ws); err != nil {
		t.Fatalf("fixture workspace check failed: %v", err)
	}

	payload := []byte(`{"info":{"id":"ses_transfer01","time":{"created":10,"updated":20},"location":{"directory":"/src/repo"}},"messages":[{"id":"m1","role":"user"}]}`)
	payloadSum := sha256.Sum256(payload)
	payloadSHA := hex.EncodeToString(payloadSum[:])

	sessionKey := sessions.Key(opencode.Agent, "ses_transfer01")
	engine := agentstate.New(opencode.State{})
	manifest := agentstate.Manifest{
		Format:          agentstate.ManifestFormat,
		Agent:           opencode.Agent,
		CLIVersion:      "2.3.0",
		NativeSessionID: "ses_transfer01",
		SessionKey:      sessionKey,
		SourceOS:        runtime.GOOS,
		SourceCWD:       "/src/repo",
		Files: []agentstate.File{{
			Path:   "package.json",
			Kind:   agentstate.KindOpaque,
			SHA256: payloadSHA,
		}},
		CreatedAt: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	manifestBytes, err := engine.MarshalManifest(manifest)
	if err != nil {
		t.Fatalf("MarshalManifest error: %v", err)
	}
	manifestSum := sha256.Sum256(manifestBytes)
	manifestSHA := hex.EncodeToString(manifestSum[:])

	const execKey = "opencode-transfer-1"
	const prefix = "/api/hub/executions/" + execKey + "/package/"
	blobs := map[string][]byte{
		manifestSHA: manifestBytes,
		payloadSHA:  payload,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		digest, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			http.NotFound(w, r)
			return
		}
		data, exists := blobs[digest]
		if !exists {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()

	xdgRoot := filepath.Join(t.TempDir(), "xdg-data")
	t.Setenv("XDG_DATA_HOME", xdgRoot)
	dataDir := t.TempDir()

	cfg := Config{
		DataDir:      dataDir,
		RunnerConfig: RunnerConfig{HubURL: server.URL},
		AgentCatalog: agentcatalog.NewConfig(),
	}
	cfg.AgentCatalog.Set(opencode.Agent, filepath.Join(xdgRoot, opencode.Agent), fakeBin)

	execView := sessions.ExecutionView{
		Key: execKey,
		Transfer: &sessions.TransferView{
			ID:              "tr-1",
			Phase:           "target",
			TargetCWD:       targetCWD,
			PreviewSHA:      manifestSHA,
			SourceWorkspace: ws,
			Target: sessions.RunView{
				ID:                "run-target-1",
				DeviceID:          "dev-target",
				NativeKey:         sessionKey,
				RuntimeGeneration: 1,
			},
		},
	}

	prepare := transferPreparation(cfg, nil, nil)

	t.Run("version_below_2.3.0_blocks_probe_gate", func(t *testing.T) {
		t.Setenv("FAKE_OPENCODE_VERSION", "2.2.9")
		if _, err := prepare(ctx, "tok", execView); !errors.Is(err, agentstate.ErrCLIVersionIncompatible) {
			t.Fatalf("got err = %v, want ErrCLIVersionIncompatible", err)
		}
	})

	t.Run("version_2.3.0_passes_probe_and_plan_without_runner_isolated_home", func(t *testing.T) {
		t.Setenv("FAKE_OPENCODE_VERSION", "2.3.0")
		report, err := prepare(ctx, "tok", execView)
		if err != nil {
			t.Fatalf("prepare failed: %v", err)
		}
		if report.Workspace.RepoKey != ws.RepoKey || report.Workspace.HeadSHA != ws.HeadSHA {
			t.Fatalf("unexpected workspace in report: %+v", report.Workspace)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "runner", "homes")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no runner/homes directory created for OpenCode, got err=%v", err)
		}
	})
}
