package opencode

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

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

func TestStateVersionRangeAndExportBlocked(t *testing.T) {
	state := State{}
	minV, maxV := state.VersionRange()
	if minV.String() != "0.0.0" || maxV.String() != "0.0.0" {
		t.Fatalf("VersionRange = (%s, %s), want (0.0.0, 0.0.0)", minV, maxV)
	}
	for _, sample := range []string{"0.0.0", "1.0.0", "99.9.9"} {
		v, ok := state.ParseVersion(sample)
		if !ok {
			t.Fatalf("ParseVersion(%q) failed", sample)
		}
		if agentstate.VersionInRange(state, v) {
			t.Fatalf("VersionInRange(%s) = true, want always false", sample)
		}
	}

	if !state.ValidSessionID("ses_abc123") || state.ValidSessionID("11111111-1111-4111-8111-111111111111") {
		t.Fatal("State.ValidSessionID drifted")
	}

	ctx := context.Background()
	ses := sessions.Session{Agent: Agent, ID: "ses_abc123", Home: t.TempDir()}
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
		{"ValidateManifest", state.ValidateManifest(agentstate.Manifest{})},
		{"ValidateFile", state.ValidateFile(agentstate.Manifest{}, agentstate.File{})},
		{"ValidateData", state.ValidateData(nil)},
		{"ValidateTarget", state.ValidateTarget(agentstate.Manifest{}, agentstate.Target{})},
		{"TargetRoot", func() error { _, err := state.TargetRoot(ses.Home, ses.Home); return err }()},
		{"TargetRel", func() error { _, err := state.TargetRel(agentstate.Manifest{}, "x", ses.Home); return err }()},
		{"Rewrite", func() error { _, err := state.Rewrite(ctx, nil, nil, agentstate.RewriteOptions{}); return err }()},
		{"PrepareRestore", func() error {
			_, err := state.PrepareRestore(agentstate.Manifest{}, agentstate.Staged{}, agentstate.Target{})
			return err
		}()},
		{"DiscoverAttachments", func() error { _, err := state.DiscoverAttachments(ctx, layout, nil); return err }()},
		{"SourceCWDWithAttachments", func() error { _, err := state.SourceCWDWithAttachments(nil, layout, "windows", nil); return err }()},
	}
	for _, check := range checks {
		if !errors.Is(check.err, agentstate.ErrUnsupported) {
			t.Errorf("%s error = %v, want errors.Is(ErrUnsupported)", check.name, check.err)
		}
	}
}
