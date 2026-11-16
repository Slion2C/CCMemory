package agentcatalog

import (
	"encoding/json"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

type claudeAgent struct{}

func (claudeAgent) Name() string           { return claude.Agent }
func (claudeAgent) Display() string        { return "Claude" }
func (claudeAgent) DefaultHomeDir() string { return ".claude" }
func (claudeAgent) LegacyHomeFlag() string { return "claude-home" }
func (claudeAgent) LegacyBinFlag() string  { return "claude-bin" }
func (claudeAgent) MatchTokens() []string  { return []string{"claude"} }
func (claudeAgent) Fallback() bool         { return false }

func (claudeAgent) Transcript() sessions.TranscriptAdapter { return claude.Transcript{} }
func (claudeAgent) State() agentstate.Adapter              { return claude.State{} }
func (claudeAgent) NativeHome(root string) string          { return root }
func (claudeAgent) IsolatedRunnerHome() bool               { return true }
func (claudeAgent) TurnEnded(raw []byte) bool              { return claude.TurnEnded(raw) }
func (claudeAgent) HistoryBase(string) (string, error)     { return "", nil }
func (claudeAgent) Occupied(string, sessions.Session) bool { return false }
func (claudeAgent) WriterLockPath(string, string) string   { return "" }
func (claudeAgent) WriterHeld(string) (bool, error)        { return false, nil }
func (claudeAgent) RecoveryRewriteData(m agentstate.Manifest) (json.RawMessage, error) {
	return m.AgentData, nil
}
func (claudeAgent) TextOnlyRecordType(typ string) bool { return claude.ClaudeRecordTypes[typ] }
func (claudeAgent) HomeFiles() []string                { return claude.NativeHomeFiles() }

func (claudeAgent) HandoffSource(cfg AgentConfig, deps HandoffDeps) handoffadapter.SourceRole {
	return handoffadapter.NewClaudeSource(
		handoffadapter.SourceConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Claude", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Engine: deps.Engine, Upload: deps.Upload,
		},
		handoffadapter.ClaudeConfig{
			Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}

func (claudeAgent) HandoffTarget(cfg AgentConfig, deps HandoffDeps) handoffadapter.TargetRole {
	return handoffadapter.NewClaudeTarget(
		handoffadapter.TargetConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Claude", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Download: deps.Download,
		},
		handoffadapter.ClaudeConfig{
			Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}
