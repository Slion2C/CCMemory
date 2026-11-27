package checkpointengine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// captureSource exposes one already discovered native session.
type captureSource struct{ items []sessions.Session }

func (s captureSource) Snapshot(context.Context, string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	return s.items, nil, nil
}

// captureWorkspaces is a deterministic Git capability: no real repository is
// needed because Capture only consumes the frozen commit and the identity it is
// told about. mutate runs once on the first Capture call, between the native
// freeze and the concurrency re-check.
type captureWorkspaces struct {
	mutate func()
	calls  int
	root   string
}

func (w *captureWorkspaces) Probe(_ context.Context, _, cwd string) WorkspaceInfo {
	if w.root == "" {
		w.root = cwd
	}
	return WorkspaceInfo{IsGit: true, WorktreeRoot: w.root, RepoKey: "git:example/repo", RemoteURL: "https://example.invalid/repo.git"}
}
func (w *captureWorkspaces) HasRepository(context.Context, string) bool { return true }
func (w *captureWorkspaces) HasRemote(context.Context, string) bool     { return true }
func (w *captureWorkspaces) Capture(_ context.Context, _ string, _ WorkspaceOptions) (WorkspaceCapture, error) {
	w.calls++
	// The production capture reads Git before the native freeze and once again
	// after it; a mutation on the second read is a genuine concurrent rewrite.
	if w.calls == 2 && w.mutate != nil {
		w.mutate()
	}
	return WorkspaceCapture{Commit: "c0ffee", Bytes: 1, Included: []string{"a.txt"}}, nil
}
func (w *captureWorkspaces) PushRemote(context.Context, string) (string, error) {
	return "refs/heads/main", nil
}
func (w *captureWorkspaces) RemoteURL(context.Context, string, string) string {
	return "https://example.invalid/repo.git"
}
func (w *captureWorkspaces) Pin(context.Context, string, string, string) error { return nil }

const captureTestSessionID = "11111111-1111-4111-8111-111111111111"

// captureSecret is a token that must be redacted from the uploaded package.
const captureSecret = "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"

// newRedactableCaptureClaude writes one Claude transcript whose assistant record
// combines the two P0-7 shapes: HTML/generic code that json.Marshal would
// escape, a Bearer token, and secret-like config keys with scalar values.
func newRedactableCaptureClaude(t *testing.T) sessions.Session {
	t.Helper()
	home := t.TempDir()
	cwd := filepath.Join(home, "work")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(home, "projects", claude.EncodeProjectDir(cwd))
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(projectDir, captureTestSessionID+".jsonl")
	records := []map[string]any{
		{
			"type": "user", "sessionId": captureTestSessionID, "cwd": cwd, "version": "2.1.316",
			"message": map[string]any{"role": "user", "content": "run the check"},
		},
		{
			"type": "assistant", "sessionId": captureTestSessionID, "cwd": cwd, "version": "2.1.316",
			"private": false, "max_token": 4096,
			"message": map[string]any{
				"role": "assistant",
				"content": "<div class=\"panel\">if a && b { return <T> }</div>\n" +
					"curl -H 'Authorization: Bearer " + captureSecret + "'",
			},
		},
	}
	var lines []string
	for _, record := range records {
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(raw))
	}
	if err := os.WriteFile(main, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sessions.Session{Key: sessions.Key(claude.Agent, captureTestSessionID), ID: captureTestSessionID, Agent: claude.Agent, CWD: cwd, File: main, Home: home}
}

func captureTestEngine(t *testing.T, item sessions.Session) *Engine {
	t.Helper()
	return New(Options{
		DataDir:    t.TempDir(),
		State:      agentstate.New(claude.State{}),
		Source:     captureSource{items: []sessions.Session{item}},
		Adapters:   map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}},
		Workspaces: &captureWorkspaces{},
	})
}

func lineageCopy(id string, item sessions.Session, home string) lineage.Copy {
	return lineage.Copy{ID: id, NativeKey: item.Key, HomeID: home}
}

func lineageClaim(device string) lineage.Claim {
	return lineage.Claim{Runtime: lineage.Runtime{DeviceID: device}}
}

func lineageRun(id string) lineage.Run { return lineage.Run{ID: id} }

// TestCaptureRedactedWorkspaceKeepsNativeCut pins P0-7 end to end: a workspace
// checkpoint whose transcript needs redaction must not report ErrSourceChanged,
// and the stored native cut/head must still describe the uploaded package while
// CoversThrough stays the canonical head derived from the original source.
func TestCaptureRedactedWorkspaceKeepsNativeCut(t *testing.T) {
	item := newRedactableCaptureClaude(t)
	evalHome, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(item.File)
	if err != nil {
		t.Fatal(err)
	}
	engine := captureTestEngine(t, item)
	receipt := runner.ProtocolReceipt{
		LineageID: "lin-capture",
		Copy:      lineageCopy("copy-capture", item, evalHome),
		Claim:     lineageClaim("dev-capture"),
		Run:       lineageRun("run-capture"),
		// A quiesced workspace package is frozen without a process gate.
		WorkspaceCapture: true,
	}
	cp, err := engine.Capture(context.Background(), CaptureRequest{Receipt: receipt, Mode: "quiesced"})
	if err != nil {
		t.Fatalf("capture with redactable transcript failed: %v", err)
	}
	if cp.Workspace == nil {
		t.Fatal("workspace checkpoint lost its Git binding")
	}
	if cp.Manifest == "" || len(cp.Objects) == 0 || cp.Recoverability != "partial" {
		t.Fatalf("unexpected checkpoint: %+v", cp)
	}
	// The canonical head must match the one the Hub derives from the original
	// native bytes, and the byte offsets must be preserved.
	canonical, err := transcriptStatsFromFile(context.Background(), item.File, claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	if cp.CoversThrough != canonical.Head {
		t.Fatalf("CoversThrough %+v is not the canonical head %+v", cp.CoversThrough, canonical.Head)
	}
	if cp.NativeCut.Offset != canonical.Cut.Offset || cp.NativeCut.Offset != int64(len(original)) {
		t.Fatalf("native cut offset %d does not cover the original %d bytes", cp.NativeCut.Offset, len(original))
	}
	// The upload must actually be redacted: the uploaded cut covers different
	// bytes than the original source, so old code's redacted-vs-source compare
	// failed with ErrSourceChanged.
	if cp.NativeCut.Hash == canonical.Cut.Hash {
		t.Fatal("uploaded checkpoint does not differ from the original: redaction did not run")
	}
	// No uploaded object may contain the token or the HTML escape form that
	// json.Marshal would have produced.
	for _, digest := range cp.Objects {
		raw, err := os.ReadFile(filepath.Join(engine.opts.DataDir, "runner", "checkpoint-objects", digest))
		if err != nil {
			t.Fatalf("read uploaded object %s: %v", digest, err)
		}
		if strings.Contains(string(raw), captureSecret) {
			t.Fatalf("object %s kept the credential", digest)
		}
		if strings.Contains(string(raw), `\u003c`) || strings.Contains(string(raw), `\u0026`) {
			t.Fatalf("object %s contains HTML-escaped code: %s", digest, raw)
		}
	}
}

// TestCaptureRedactedWorkspaceIsStable repeats the capture: the same unchanged
// source must produce a stable manifest, never a persistent ErrSourceChanged.
func TestCaptureRedactedWorkspaceIsStable(t *testing.T) {
	item := newRedactableCaptureClaude(t)
	evalHome, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	engine := captureTestEngine(t, item)
	receipt := runner.ProtocolReceipt{
		LineageID:        "lin-capture",
		Copy:             lineageCopy("copy-capture", item, evalHome),
		Claim:            lineageClaim("dev-capture"),
		Run:              lineageRun("run-capture"),
		WorkspaceCapture: true,
	}
	first, err := engine.Capture(context.Background(), CaptureRequest{Receipt: receipt, Mode: "quiesced"})
	if err != nil {
		t.Fatalf("first capture: %v", err)
	}
	second, err := engine.Capture(context.Background(), CaptureRequest{Receipt: receipt, Mode: "quiesced"})
	if err != nil {
		t.Fatalf("second capture reported a false source change: %v", err)
	}
	if first.Manifest != second.Manifest || first.NativeCut != second.NativeCut || first.CoversThrough != second.CoversThrough {
		t.Fatalf("stable source produced different packages: %+v -> %+v", first, second)
	}
	if first.ID == second.ID {
		t.Fatal("each capture needs its own checkpoint ID")
	}
}

// TestCaptureRedactedWorkspaceDetectsRealSourceChange makes sure the
// pre-redaction guard still reports a genuine concurrent rewrite.
func TestCaptureRedactedWorkspaceDetectsRealSourceChange(t *testing.T) {
	item := newRedactableCaptureClaude(t)
	evalHome, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	// Appending a record during the first Git capture is a real rewrite that
	// happens between the native freeze and the concurrency re-check.
	original, err := os.ReadFile(item.File)
	if err != nil {
		t.Fatal(err)
	}
	extra := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"version":"2.1.316","message":{"role":"user","content":"late write"}}`+"\n", captureTestSessionID, item.CWD)
	workspaces := &captureWorkspaces{mutate: func() {
		if err := os.WriteFile(item.File, append(original, []byte(extra)...), 0o600); err != nil {
			t.Errorf("append concurrent write: %v", err)
		}
	}}
	engine := New(Options{
		DataDir:    t.TempDir(),
		State:      agentstate.New(claude.State{}),
		Source:     captureSource{items: []sessions.Session{item}},
		Adapters:   map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}},
		Workspaces: workspaces,
	})
	receipt := runner.ProtocolReceipt{
		LineageID:        "lin-capture",
		Copy:             lineageCopy("copy-capture", item, evalHome),
		Claim:            lineageClaim("dev-capture"),
		Run:              lineageRun("run-capture"),
		WorkspaceCapture: true,
	}
	_, err = engine.Capture(context.Background(), CaptureRequest{Receipt: receipt, Mode: "quiesced"})
	if err == nil || !strings.Contains(err.Error(), agentstate.ErrSourceChanged.Error()) {
		t.Fatalf("concurrent source rewrite = %v, want ErrSourceChanged", err)
	}
}
