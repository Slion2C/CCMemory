package agentcatalog

import (
	"encoding/json"
	"fmt"
	"os"

	"agentrepo/internal/agents/opencode"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

type opencodeAgent struct {
	bin string
}

func (a opencodeAgent) withConfig(cfg AgentConfig) Agent {
	a.bin = cfg.Bin
	return a
}

func (opencodeAgent) Name() string           { return opencode.Agent }
func (opencodeAgent) Display() string        { return "OpenCode" }
func (opencodeAgent) DefaultHomeDir() string { return ".local/share/opencode" }
func (opencodeAgent) LegacyHomeFlag() string { return "" }
func (opencodeAgent) LegacyBinFlag() string  { return "" }
func (opencodeAgent) MatchTokens() []string  { return nil }
func (opencodeAgent) Fallback() bool         { return false }

func (a opencodeAgent) runner() opencode.Runner {
	return opencode.ExecRunner{
		Bin:     a.bin,
		Environ: os.Environ,
	}
}

func (a opencodeAgent) Transcript() sessions.TranscriptAdapter {
	return opencode.Transcript{Runner: a.runner()}
}

func (a opencodeAgent) State() agentstate.Adapter {
	return opencode.State{Runner: a.runner()}
}
func (opencodeAgent) NativeHome(root string) string          { return opencode.NativeHome(root) }
func (opencodeAgent) IsolatedRunnerHome() bool               { return false }
func (opencodeAgent) TurnEnded(raw []byte) bool              { return opencode.TurnEnded(raw) }
func (opencodeAgent) HistoryBase(string) (string, error)     { return "", nil }
func (opencodeAgent) Occupied(string, sessions.Session) bool { return false }
func (opencodeAgent) WriterLockPath(string, string) string   { return "" }
func (opencodeAgent) WriterHeld(string) (bool, error)        { return false, nil }
func (opencodeAgent) RecoveryRewriteData(agentstate.Manifest) (json.RawMessage, error) {
	return nil, fmt.Errorf("%w：OpenCode 原生状态包尚未支持（见 ADR-0007）", agentstate.ErrUnsupported)
}
func (opencodeAgent) TextOnlyRecordType(string) bool { return false }
func (opencodeAgent) HomeFiles() []string            { return nil }

func (opencodeAgent) HandoffSource(cfg AgentConfig, deps HandoffDeps) handoffadapter.SourceRole {
	return handoffadapter.NewOpenCodeSource(
		handoffadapter.SourceConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "OpenCode", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Engine: deps.Engine, Upload: deps.Upload,
		},
		handoffadapter.OpenCodeConfig{
			DataDir: deps.DataDir, Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}

func (opencodeAgent) HandoffTarget(cfg AgentConfig, deps HandoffDeps) handoffadapter.TargetRole {
	return handoffadapter.NewOpenCodeTarget(
		handoffadapter.TargetConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "OpenCode", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Download: deps.Download,
		},
		handoffadapter.OpenCodeConfig{
			DataDir: deps.DataDir, Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}
