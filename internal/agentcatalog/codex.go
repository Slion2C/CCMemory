package agentcatalog

import (
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

type codexAgent struct{}

func (codexAgent) Name() string           { return codex.CodexAgent }
func (codexAgent) Display() string        { return "Codex" }
func (codexAgent) DefaultHomeDir() string { return ".codex" }
func (codexAgent) HomeEnv() string        { return "CODEX_HOME" }
func (codexAgent) LegacyHomeFlag() string { return "codex-home" }
func (codexAgent) LegacyBinFlag() string  { return "codex-bin" }
func (codexAgent) MatchTokens() []string  { return nil }
func (codexAgent) Fallback() bool         { return true }

func (codexAgent) Transcript() sessions.TranscriptAdapter { return codex.Transcript{} }
func (codexAgent) State() agentstate.Adapter              { return codex.State{} }
func (codexAgent) TurnEnded(raw []byte) bool              { return codex.TurnEnded(raw) }
func (codexAgent) HistoryBase(path string) (string, error) {
	return codex.HistoryBase(path)
}
func (codexAgent) Occupied(home string, item sessions.Session) bool {
	return codex.NativeSessionOccupied(home, item)
}
func (codexAgent) HomeFiles() []string { return codex.NativeHomeFiles() }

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
