package agentcatalog

import (
	"encoding/json"

	"agentrepo/internal/agents/pi"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

type piAgent struct{}

func (piAgent) Name() string           { return pi.Agent }
func (piAgent) Display() string        { return "Pi" }
func (piAgent) DefaultHomeDir() string { return ".pi/agent" }
func (piAgent) LegacyHomeFlag() string { return "" }
func (piAgent) LegacyBinFlag() string  { return "" }
func (piAgent) MatchTokens() []string  { return nil }
func (piAgent) Fallback() bool         { return false }

func (piAgent) Transcript() sessions.TranscriptAdapter { return pi.Transcript{} }
func (piAgent) State() agentstate.Adapter              { return pi.State{} }
func (piAgent) NativeHome(root string) string          { return pi.NativeHome(root) }
func (piAgent) IsolatedRunnerHome() bool               { return true }
func (piAgent) TurnEnded(raw []byte) bool              { return pi.TurnEnded(raw) }
func (piAgent) HistoryBase(string) (string, error)     { return "", nil }
func (piAgent) Occupied(string, sessions.Session) bool { return false }
func (piAgent) WriterLockPath(string, string) string   { return "" }
func (piAgent) WriterHeld(string) (bool, error)        { return false, nil }
func (piAgent) RecoveryRewriteData(agentstate.Manifest) (json.RawMessage, error) {
	return nil, nil
}
func (piAgent) TextOnlyRecordType(typ string) bool { return pi.RecordTypes[typ] }
func (piAgent) HomeFiles() []string                { return pi.NativeHomeFiles() }

func (piAgent) HandoffSource(cfg AgentConfig, deps HandoffDeps) handoffadapter.SourceRole {
	return handoffadapter.NewPiSource(
		handoffadapter.SourceConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Pi", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Engine: deps.Engine, Upload: deps.Upload,
		},
		handoffadapter.PiConfig{
			Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}

func (piAgent) HandoffTarget(cfg AgentConfig, deps HandoffDeps) handoffadapter.TargetRole {
	return handoffadapter.NewPiTarget(
		handoffadapter.TargetConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Pi", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Download: deps.Download,
		},
		handoffadapter.PiConfig{
			Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}
