package opencode_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents/opencode"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/storage/sessionfs"
)

type stubRunner struct {
	fn func(ctx context.Context, home, method, path string) ([]byte, error)
}

func (s stubRunner) API(ctx context.Context, home, method, path string) ([]byte, error) {
	return s.fn(ctx, home, method, path)
}

func TestSessionFSOpenCodeDiscoveryAndHistory(t *testing.T) {
	mainRaw, err := os.ReadFile(filepath.Join("testdata", "main_session.json"))
	if err != nil {
		t.Fatal(err)
	}
	subRaw, err := os.ReadFile(filepath.Join("testdata", "subagent_session.json"))
	if err != nil {
		t.Fatal(err)
	}

	type envelope struct {
		Data opencode.ExportData `json:"data"`
	}
	var mainEnv, subEnv envelope
	if err := json.Unmarshal(mainRaw, &mainEnv); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(subRaw, &subEnv); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	derivedDir := t.TempDir()
	runner := stubRunner{
		fn: func(_ context.Context, _ string, method, path string) ([]byte, error) {
			if method != "GET" {
				return nil, errors.New("unexpected non-GET")
			}
			switch path {
			case "/api/experimental/session/ses_main001/export":
				return mainRaw, nil
			case "/api/experimental/session/ses_sub001/export":
				return subRaw, nil
			default:
				return json.Marshal(struct {
					Data []opencode.SessionInfo `json:"data"`
				}{
					Data: []opencode.SessionInfo{mainEnv.Data.Info, subEnv.Data.Info},
				})
			}
		},
	}

	adapter := opencode.Transcript{Runner: runner}
	cat := sessionfs.New(
		[]sessions.Root{{Agent: opencode.Agent, Home: home}},
		adapter,
	)
	cat.DerivedDir = derivedDir

	listed, warnings := cat.Refresh()
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(listed) != 1 {
		t.Fatalf("listed = %d, want 1 (sub-agent excluded): %+v", len(listed), listed)
	}
	if listed[0].ID != "ses_main001" || listed[0].Title != "Fix build failure" {
		t.Fatalf("unexpected session: %+v", listed[0])
	}

	history, err := sessionfs.ReadHistory(listed[0], 0, adapter)
	if err != nil || len(history.Warnings) != 0 {
		t.Fatalf("ReadHistory err=%v warns=%v", err, history.Warnings)
	}
	if len(history.Messages) == 0 || history.Messages[0].Role != "user" || history.Messages[0].Text != "Run tests and inspect failures" {
		t.Fatalf("unexpected history: %+v", history.Messages)
	}

	streamer := sessionfs.Streamer{
		Adapters:   []sessions.TranscriptAdapter{adapter},
		DerivedDir: derivedDir,
	}
	turnState, err := streamer.TurnState(listed[0])
	if err != nil {
		t.Fatalf("TurnState error: %v", err)
	}
	if turnState != sessions.TurnIdle {
		t.Fatalf("TurnState = %v, want TurnIdle", turnState)
	}
}

func TestSessionFSAbsentOpenCodeHomeProducesNoWarning(t *testing.T) {
	missingHome := filepath.Join(t.TempDir(), "does-not-exist", "opencode")
	called := false
	runner := stubRunner{
		fn: func(context.Context, string, string, string) ([]byte, error) {
			called = true
			return nil, errors.New("should not run when native home does not exist")
		},
	}

	cat := sessionfs.New(
		[]sessions.Root{{Agent: opencode.Agent, Home: missingHome}},
		opencode.Transcript{Runner: runner},
	)
	cat.DerivedDir = t.TempDir()

	listed, warnings := cat.Refresh()
	if len(warnings) != 0 || len(listed) != 0 {
		t.Fatalf("got listed=%+v warnings=%v, want empty and silent", listed, warnings)
	}
	if called {
		t.Fatal("Runner was called even though OpenCode home does not exist")
	}
}
