package httpapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
	"agentrepo/internal/testsupport"
)

func TestOpenPreflightFailuresHaveStableCompatibleResponses(t *testing.T) {
	for _, reason := range []string{"native_busy", "native_probe_unknown"} {
		t.Run(reason, func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			writeCodexTranscript(t, home, cwd)
			catalog := testsupport.NewCatalog([]sessions.Root{{Agent: "codex", Home: home}})
			catalog.Refresh()
			s, manager := testTerminalServer(t, catalog, t.TempDir())
			opened := false
			manager.Open = func(string, string) error { opened = true; return nil }
			manager.SetPreflight(func(spec terminal.Spec) error {
				if spec.SessionID != testID || spec.Home != home || spec.Key != sessions.Key("codex", testID) {
					t.Fatalf("preflight identity = %+v", spec)
				}
				return &terminal.LaunchError{Reason: reason, Message: "readable probe diagnostic"}
			})
			w := serve(t, s, "POST", "/api/sessions/"+sessions.Key("codex", testID)+"/open", "127.0.0.1:7433", "", "", "application/json", "{}")
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != 409 || body["error"] != "readable probe diagnostic" || body["reason"] != reason || body["launchId"] != "" || body["status"] != "" || opened {
				t.Fatalf("preflight response: code=%d opened=%v body=%v", w.Code, opened, body)
			}
			entries, err := os.ReadDir(filepath.Join(manager.Dir, "launches"))
			if err != nil || len(entries) != 0 {
				t.Fatalf("preflight left artifacts: entries=%v err=%v", entries, err)
			}
		})
	}
}
