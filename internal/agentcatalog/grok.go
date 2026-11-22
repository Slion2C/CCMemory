package agentcatalog

import (
	"encoding/json"

	"agentrepo/internal/agents/grok"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

type grokAgent struct{}

func (grokAgent) Name() string           { return grok.Agent }
func (grokAgent) Display() string        { return "Grok" }
func (grokAgent) DefaultHomeDir() string { return ".grok" }
func (grokAgent) LegacyHomeFlag() string { return "" }
func (grokAgent) LegacyBinFlag() string  { return "" }
func (grokAgent) MatchTokens() []string  { return nil }
func (grokAgent) Fallback() bool         { return false }

func (grokAgent) Transcript() sessions.TranscriptAdapter { return grok.Transcript{} }
func (grokAgent) State() agentstate.Adapter              { return grok.State{} }
func (grokAgent) NativeHome(root string) string          { return grok.NativeHome(root) }
func (grokAgent) IsolatedRunnerHome() bool               { return true }
func (grokAgent) TurnEnded(raw []byte) bool              { return grok.TurnEnded(raw) }
func (grokAgent) HistoryBase(string) (string, error)     { return "", nil }
func (grokAgent) Occupied(string, sessions.Session) bool { return false }
func (grokAgent) WriterLockPath(string, string) string   { return "" }
func (grokAgent) WriterHeld(string) (bool, error)        { return false, nil }
func (grokAgent) RecoveryRewriteData(agentstate.Manifest) (json.RawMessage, error) {
	return nil, nil
}
func (grokAgent) TextOnlyRecordType(typ string) bool { return grok.RecordTypes[typ] }
func (grokAgent) HomeFiles() []string                { return grok.NativeHomeFiles() }

func (grokAgent) HandoffSource(cfg AgentConfig, deps HandoffDeps) handoffadapter.SourceRole {
	return handoffadapter.NewGrokSource(
		handoffadapter.SourceConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Grok", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Engine: deps.Engine, Upload: deps.Upload,
		},
		handoffadapter.GrokConfig{
			Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}

func (grokAgent) HandoffTarget(cfg AgentConfig, deps HandoffDeps) handoffadapter.TargetRole {
	return handoffadapter.NewGrokTarget(
		handoffadapter.TargetConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Grok", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Download: deps.Download,
		},
		handoffadapter.GrokConfig{
			Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}
