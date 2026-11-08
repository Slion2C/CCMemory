package main

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
)

// Release builders set these package-main strings with -ldflags -X. Ordinary
// development builds retain explicit unknowns instead of guessing from cwd/env.
var (
	releaseVersion        = "dev"
	releaseCommit         = "unknown"
	releaseBuildTime      = "unknown"
	releaseSourceState    = "unknown"
	releaseFrontendSHA256 = "unknown"
)

type versionInfo struct {
	Version        string `json:"version"`
	Commit         string `json:"commit"`
	BuildTime      string `json:"build_time"`
	SourceState    string `json:"source_state"`
	GoVersion      string `json:"go_version"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	FrontendSHA256 string `json:"frontend_sha256"`
}

func currentVersion() versionInfo {
	return versionInfo{
		Version:        releaseVersion,
		Commit:         releaseCommit,
		BuildTime:      releaseBuildTime,
		SourceState:    releaseSourceState,
		GoVersion:      runtime.Version(),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		FrontendSHA256: releaseFrontendSHA256,
	}
}

// handleVersion recognizes only the first argument. In particular, worker
// arguments and subcommand flags are never scanned for a global version flag.
func handleVersion(args []string, out io.Writer) (bool, error) {
	if len(args) == 0 || args[0] != "--version" {
		return false, nil
	}
	jsonOutput := len(args) == 2 && args[1] == "--json"
	if len(args) != 1 && !jsonOutput {
		// Do not echo unrecognized input: it could contain a credential or path.
		return true, fmt.Errorf("usage: agentrepo --version [--json]; no other arguments are accepted")
	}
	return true, writeVersion(out, currentVersion(), jsonOutput)
}

func writeVersion(out io.Writer, info versionInfo, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(out).Encode(info)
	}
	// Quoting keeps this a single physical line even if malformed build metadata
	// contains newlines, tabs or terminal escape characters.
	_, err := fmt.Fprintf(out,
		"agentrepo version=%q commit=%q build_time=%q source_state=%q go_version=%q os=%q arch=%q frontend_sha256=%q\n",
		info.Version, info.Commit, info.BuildTime, info.SourceState,
		info.GoVersion, info.OS, info.Arch, info.FrontendSHA256)
	return err
}

// dispatchEntry runs before the worker entry, argument parser, home-directory
// lookup, signal registration and app.Run. The callback owns normal startup;
// version errors never fall through to it.
func dispatchEntry(args []string, out, errOut io.Writer, startup func([]string) int) int {
	handled, err := handleVersion(args, out)
	if handled {
		if err != nil {
			fmt.Fprintln(errOut, "agentrepo:", err)
			return 2
		}
		return 0
	}
	return startup(args)
}
