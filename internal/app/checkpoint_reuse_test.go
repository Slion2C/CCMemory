package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// This fixture supplies only the idle boundary; capture/export/Git are real.
type checkpointReuseIdle struct{}

func (checkpointReuseIdle) Acquire(ctx context.Context, _ sessions.Session) (context.Context, func(), error) {
	return ctx, func() {}, nil
}
func (checkpointReuseIdle) StillIdle(sessions.Session) bool { return true }

func TestCheckpointSavePathsReuseCodeWhenOnlyHistoryChanges(t *testing.T) {
	for _, tc := range []struct {
		name, mode                 string
		manual, observed, noRemote bool
		legacy, branch             bool
	}{
		{name: "managed-manual", mode: "live", manual: true},
		{name: "managed-background", mode: "live"},
		{name: "stopped", mode: "quiesced"},
		{name: "manual-after-stop", mode: "quiesced", manual: true},
		{name: "checkpoint-branch", mode: "quiesced", manual: true, branch: true},
		{name: "observed-manual", mode: "live", manual: true, observed: true},
		{name: "local-only", mode: "quiesced", noRemote: true},
		{name: "legacy-transfer", mode: "quiesced", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			item, _ := newCaptureClaude(t)
			originalCWD, _ := json.Marshal(item.CWD)
			history, err := os.ReadFile(item.File)
			if err != nil {
				t.Fatal(err)
			}
			remote := "https://example.invalid/reuse/demo.git"
			if tc.noRemote {
				remote = ""
			}
			item.CWD = repoFixture(t, remote)
			newCWD, _ := json.Marshal(item.CWD)
			item.File = filepath.Join(item.Home, "projects", claude.EncodeProjectDir(item.CWD), item.ID+".jsonl")
			if err := os.MkdirAll(filepath.Dir(item.File), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(item.File, bytes.ReplaceAll(history, originalCWD, newCWD), 0600); err != nil {
				t.Fatal(err)
			}
			home, err := filepath.EvalSymlinks(item.Home)
			if err != nil {
				t.Fatal(err)
			}
			e := checkpointengine.New(checkpointengine.Options{
				DataDir: t.TempDir(), State: agentcatalog.Default().StateEngine(),
				Source:     fixedSource{items: []sessions.Session{item}},
				Adapters:   map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}},
				Workspaces: workspaceSnapshotAdapter{}, Bundles: codeBundleAdapter{},
			})
			r := runner.ProtocolReceipt{
				LineageID: "original", Copy: lineage.Copy{ID: "copy", NativeKey: item.Key, HomeID: home},
				Claim: lineage.Claim{Runtime: lineage.Runtime{DeviceID: "A"}},
				Run:   lineage.Run{ID: "managed", Origin: "hub"}, WorkspaceCapture: true, ManualCheckpoint: tc.manual,
			}
			if tc.branch {
				r.LineageID = "checkpoint-branch"
			}
			if tc.observed {
				r.Run = lineage.Run{}
			}
			req := checkpointengine.CaptureRequest{Receipt: r, Mode: tc.mode, Legacy: tc.legacy, Quiescence: checkpointReuseIdle{}}
			first, err := e.Capture(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			record, err := json.Marshal(map[string]any{"type": "user", "sessionId": item.ID, "cwd": item.CWD, "version": "2.1.316", "message": map[string]string{"role": "user", "content": "new conversation, no code edits"}})
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(item.File, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := f.Write(append(record, '\n'))
			closeErr := f.Close()
			if writeErr != nil || closeErr != nil {
				t.Fatalf("append history: %v %v", writeErr, closeErr)
			}
			second, err := e.Capture(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if second.ID == first.ID || second.NativeCut.Offset <= first.NativeCut.Offset || second.Manifest == first.Manifest {
				t.Fatal("new native history was not independently checkpointed")
			}
			wantWorkspace := !tc.observed && !tc.noRemote && !tc.legacy
			if wantWorkspace {
				head := repoGit(t, item.CWD, "rev-parse", "HEAD")
				if first.Workspace == nil || second.Workspace == nil || first.Workspace.Commit != head || second.Workspace.Commit != head {
					t.Fatal("unchanged workspace created a new code commit")
				}
				if first.Code != nil || second.Code != nil {
					t.Fatal("workspace path also generated a competing code bundle")
				}
			} else if first.Workspace != nil || second.Workspace != nil || first.Code == nil || second.Code == nil || first.Code.SnapshotSHA != second.Code.SnapshotSHA || first.Code.TreeSHA != second.Code.TreeSHA {
				t.Fatal("native-only path changed the code snapshot")
			}
		})
	}
}
