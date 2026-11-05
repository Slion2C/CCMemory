package app

import (
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/terminal"
)

// localSessionPreflight observes the native writer lock without retaining or
// deleting it. It is not an acquisition guarantee; the native client still owns
// the final resume/acquisition decision after this point-in-time check.
func localSessionPreflight(probe func(string) (bool, error)) func(terminal.Spec) error {
	if probe == nil {
		probe = codex.WriterHold
	}
	return func(spec terminal.Spec) error {
		if spec.SessionID == "" || spec.Agent != codex.CodexAgent {
			return nil
		}
		if spec.Home == "" {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: "Native session occupancy is unknown: missing Codex home"}
		}
		home, err := filepath.EvalSymlinks(spec.Home)
		if err == nil {
			var info os.FileInfo
			info, err = os.Stat(home)
			if err == nil && !info.IsDir() {
				err = fmt.Errorf("Codex home is not a directory")
			}
		}
		if err != nil {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("Native session home check failed; launch was not started: %v", err)}
		}
		held, err := probe(codex.WriterLockPath(home, spec.SessionID))
		if err != nil {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("Native session occupancy check failed; launch was not started: %v", err)}
		}
		if held {
			return &terminal.LaunchError{Reason: "native_busy", Message: "Native session is open in another Codex client; close that client before retrying"}
		}
		return nil
	}
}
