package app

import (
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/terminal"
)

// localSessionPreflight observes the native writer lock without retaining or
// deleting it. It is not an acquisition guarantee; the native client still owns
// the final resume/acquisition decision after this point-in-time check.
func localSessionPreflight(catalog *agentcatalog.Catalog, probe func(string) (bool, error)) func(terminal.Spec) error {
	if catalog == nil {
		catalog = agentcatalog.Default()
	}
	return func(spec terminal.Spec) error {
		if spec.SessionID == "" || catalog.WriterLockPath(spec.Agent, "x", spec.SessionID) == "" {
			return nil
		}
		display := catalog.Display(spec.Agent)
		if spec.Home == "" {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("Native session occupancy is unknown: missing %s home", display)}
		}
		home, err := filepath.EvalSymlinks(spec.Home)
		if err == nil {
			var info os.FileInfo
			info, err = os.Stat(home)
			if err == nil && !info.IsDir() {
				err = fmt.Errorf("%s home is not a directory", display)
			}
		}
		if err != nil {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("Native session home check failed; launch was not started: %v", err)}
		}
		lockPath := catalog.WriterLockPath(spec.Agent, home, spec.SessionID)
		if lockPath == "" {
			return nil
		}
		var held bool
		if probe != nil {
			held, err = probe(lockPath)
		} else {
			held, err = catalog.WriterHeld(spec.Agent, lockPath)
		}
		if err != nil {
			return &terminal.LaunchError{Reason: "native_probe_unknown", Message: fmt.Sprintf("Native session occupancy check failed; launch was not started: %v", err)}
		}
		if held {
			return &terminal.LaunchError{Reason: "native_busy", Message: fmt.Sprintf("Native session is open in another %s client; close that client before retrying", display)}
		}
		return nil
	}
}
