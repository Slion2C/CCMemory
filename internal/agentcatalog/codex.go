package agentcatalog

import (
	"encoding/json"
	"fmt"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

type codexAgent struct{}

func (codexAgent) Name() string           { return codex.CodexAgent }
func (codexAgent) Display() string        { return "Codex" }
func (codexAgent) DefaultHomeDir() string { return ".codex" }
func (codexAgent) LegacyHomeFlag() string { return "codex-home" }
func (codexAgent) LegacyBinFlag() string  { return "codex-bin" }
func (codexAgent) MatchTokens() []string  { return nil }
func (codexAgent) Fallback() bool         { return true }

func (codexAgent) Transcript() sessions.TranscriptAdapter { return codex.Transcript{} }
func (codexAgent) State() agentstate.Adapter              { return codex.State{} }
func (codexAgent) NativeHome(root string) string          { return root }
func (codexAgent) IsolatedRunnerHome() bool               { return true }
func (codexAgent) TurnEnded(raw []byte) bool              { return codex.TurnEnded(raw) }
func (codexAgent) HistoryBase(path string) (string, error) {
	return codex.HistoryBase(path)
}
func (codexAgent) Occupied(home string, item sessions.Session) bool {
	return codex.NativeSessionOccupied(home, item)
}
func (codexAgent) WriterLockPath(home, sessionID string) string {
	return codex.WriterLockPath(home, sessionID)
}
func (codexAgent) WriterHeld(path string) (bool, error) {
	return codex.WriterHold(path)
}
func (codexAgent) RecoveryRewriteData(manifest agentstate.Manifest) (json.RawMessage, error) {
	if len(manifest.AgentData) == 0 {
		return nil, nil
	}
	pkg, err := codex.DecodeCodexPackage(manifest.AgentData)
	if err != nil {
		return nil, fmt.Errorf("%w: codex package data is not supported", agentstate.ErrUnsupported)
	}
	if len(pkg.Nodes) != 1 || pkg.Main != pkg.Nodes[0].Path || pkg.Nodes[0].Base != nil {
		return nil, fmt.Errorf("%w: codex dependency chain is outside the text-only scope", agentstate.ErrUnsupported)
	}
	data, err := json.Marshal(struct {
		CWDs []string `json:"recordedCwds,omitempty"`
	}{CWDs: pkg.Nodes[0].CWDs})
	if err != nil {
		return nil, err
	}
	return data, nil
}
func (codexAgent) TextOnlyRecordType(string) bool { return true }
func (codexAgent) HomeFiles() []string            { return codex.NativeHomeFiles() }

func (codexAgent) HandoffSource(cfg AgentConfig, deps HandoffDeps) handoffadapter.SourceRole {
	return handoffadapter.NewCodexSource(
		handoffadapter.SourceConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Codex", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Engine: deps.Engine, Upload: deps.Upload,
		},
		handoffadapter.CodexConfig{
			Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}

func (codexAgent) HandoffTarget(cfg AgentConfig, deps HandoffDeps) handoffadapter.TargetRole {
	return handoffadapter.NewCodexTarget(
		handoffadapter.TargetConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Codex", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Download: deps.Download,
		},
		handoffadapter.CodexConfig{
			Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}
