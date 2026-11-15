package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	command "agentrepo/internal/agents/command"
	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
)

// State implements agentstate.Adapter for OpenCode so the catalogue and
// readiness probes work while native state export and restore remain explicitly
// blocked until phase 6.
type State struct{}

var (
	_ agentstate.Adapter              = State{}
	_ agentstate.PackageRestorer      = State{}
	_ agentstate.AttachmentDiscoverer = State{}
	_ agentstate.AttachmentSourceCWD  = State{}
	_ sessions.SessionIDValidator     = State{}
)

func unsupportedStateError() error {
	return fmt.Errorf("%w：OpenCode 原生状态包尚未支持（见 ADR-0007）", agentstate.ErrUnsupported)
}

func (State) Name() string { return Agent }

func (State) ValidSessionID(id string) bool { return ValidSessionID(id) }

func (State) VersionRange() (agentstate.Version, agentstate.Version) {
	zero := agentstate.MustParseVersion("0.0.0")
	return zero, zero
}

func (State) Layout(sessions.Session) (agentstate.Layout, error) {
	return agentstate.Layout{}, unsupportedStateError()
}

func (State) Collect(agentstate.Layout) ([]agentstate.SourceFile, []string, error) {
	return nil, nil, unsupportedStateError()
}

func (State) MainKind() string { return agentstate.KindTranscript }

func (State) RecordInfo([]byte) (agentstate.RecordInfo, error) {
	return agentstate.RecordInfo{}, unsupportedStateError()
}

func (State) SourceCWD(map[string]agentstate.Scan, agentstate.Layout, string) (string, error) {
	return "", unsupportedStateError()
}

func (State) EncodeData(context.Context, sessions.Session, agentstate.Layout, []agentstate.SourceFile) (json.RawMessage, error) {
	return nil, unsupportedStateError()
}

func (State) ValidateManifest(agentstate.Manifest) error { return unsupportedStateError() }

func (State) ValidateFile(agentstate.Manifest, agentstate.File) error {
	return unsupportedStateError()
}

func (State) FileKinds() map[string]bool { return nil }

func (State) ValidateData(json.RawMessage) error { return unsupportedStateError() }

func (State) ValidateTarget(agentstate.Manifest, agentstate.Target) error {
	return unsupportedStateError()
}

func (State) TargetRoot(string, string) (string, error) { return "", unsupportedStateError() }

func (State) TargetRel(agentstate.Manifest, string, string) (string, error) {
	return "", unsupportedStateError()
}

func (State) Transforms(string) bool { return false }

func (State) Rewrite(context.Context, io.Writer, io.Reader, agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	return agentstate.RewriteStats{}, unsupportedStateError()
}

func (State) PrepareRestore(agentstate.Manifest, agentstate.Staged, agentstate.Target) (agentstate.RestorePreparation, error) {
	return agentstate.RestorePreparation{}, unsupportedStateError()
}

func (State) DiscoverAttachments(context.Context, agentstate.Layout, []agentstate.SourceFile) ([]agentstate.AttachmentRefSource, error) {
	return nil, unsupportedStateError()
}

func (State) SourceCWDWithAttachments(map[string]agentstate.Scan, agentstate.Layout, string, []agentstate.AttachmentRefSource) (string, error) {
	return "", unsupportedStateError()
}

func (State) CLI() command.CLI { return CLI }

func (State) ResolveHome(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode"), nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w：无法确定用户目录：%v", agentstate.ErrProbeFailed, err)
	}
	return filepath.Join(userHome, ".local", "share", "opencode"), nil
}

func (State) ProbeEnv(base []string, home string) []string {
	return command.Environment(CLI, home, base)
}

func (State) VersionArgs() []string { return []string{"--version"} }

func (State) AuthArgs() []string { return []string{"auth", "list", "--format", "json"} }

func (State) ParseVersion(text string) (agentstate.Version, bool) {
	return agentstate.ParseVersion(text)
}

func (State) ParseAuth(text string) (agentstate.AuthStatus, error) {
	var entries []struct {
		ID          string            `json:"id"`
		Connections []json.RawMessage `json:"connections"`
	}
	if err := json.Unmarshal([]byte(text), &entries); err != nil {
		return agentstate.AuthStatus{Detail: "认证状态输出不是合法 JSON"}, nil
	}
	methods := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	ready := false
	for _, entry := range entries {
		if len(entry.Connections) == 0 {
			continue
		}
		ready = true
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		methods = append(methods, id)
	}
	if !ready {
		return agentstate.AuthStatus{Detail: "OpenCode 未配置可用认证，请先运行 opencode auth login"}, nil
	}
	return agentstate.AuthStatus{
		Ready:  true,
		Method: strings.Join(methods, ","),
	}, nil
}
