package command

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

var managedHelpCache sync.Map

type helpKey struct {
	path     string
	size     int64
	modified int64
}

// ManagedArgs keeps a supported Codex TUI inside the supervised process tree.
// Recent CLIs otherwise use a shared daemon whose Unix socket is derived from
// CODEX_HOME and fails for long restored-home paths, including on Windows.
// Older CLIs without this option keep their existing invocation.
func ManagedArgs(agent, executable string, args []string) []string {
	if agent != "codex" {
		return args
	}
	info, err := os.Stat(executable)
	if err != nil {
		return args
	}
	key := helpKey{executable, info.Size(), info.ModTime().UnixNano()}
	supported, cached := managedHelpCache.Load(key)
	if !cached {
		supported = supportsNoDaemon(executable)
		managedHelpCache.Store(key, supported)
	}
	if !supported.(bool) {
		return args
	}
	return append([]string{"--no-daemon"}, args...)
}

func supportsNoDaemon(executable string) bool {
	bin, args, err := Program(executable, "--help")
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var output limitedHelp
	cmd.Stdout, cmd.Stderr = &output, io.Discard
	if err := cmd.Run(); err != nil {
		return false
	}
	for _, field := range strings.Fields(string(output)) {
		if field == "--no-daemon" {
			return true
		}
	}
	return false
}

type limitedHelp []byte

func (b *limitedHelp) Write(p []byte) (int, error) {
	n := len(p)
	if available := 64*1024 - len(*b); available > 0 {
		if len(p) > available {
			p = p[:available]
		}
		*b = append(*b, p...)
	}
	return n, nil
}
