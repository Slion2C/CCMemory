package agentcatalog

import (
	"encoding/json"
	"fmt"
	"os"

	"agentrepo/internal/agents/agy"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

type agyAgent struct {
	bin string
}

func (a agyAgent) withConfig(cfg AgentConfig) Agent {
	a.bin = cfg.Bin
	return a
}

func (agyAgent) Name() string           { return agy.Agent }
func (agyAgent) Display() string        { return "Antigravity" }
func (agyAgent) DefaultHomeDir() string { return ".gemini/antigravity-cli" }
func (agyAgent) LegacyHomeFlag() string { return "" }
func (agyAgent) LegacyBinFlag() string  { return "" }
func (agyAgent) MatchTokens() []string  { return nil }
func (agyAgent) Fallback() bool         { return false }

func (a agyAgent) runner() agy.ExecRunner {
	return agy.ExecRunner{
		Bin:     a.bin,
		Environ: os.Environ,
	}
}

func (agyAgent) Transcript() sessions.TranscriptAdapter { return agy.Transcript{} }

func (a agyAgent) State() agentstate.Adapter {
	return agy.State{Runner: a.runner()}
}

func (agyAgent) NativeHome(root string) string { return agy.NativeHome(root) }
func (agyAgent) IsolatedRunnerHome() bool      { return false }
func (agyAgent) TurnEnded(raw []byte) bool     { return agy.TurnEnded(raw) }
func (agyAgent) HistoryBase(string) (string, error) {
	return "", nil
}
func (agyAgent) Occupied(home string, item sessions.Session) bool {
	return agy.NativeSessionOccupied(home, item)
}
func (agyAgent) WriterLockPath(home, sessionID string) string {
	return agy.WriterLockPath(home, sessionID)
}
func (agyAgent) WriterHeld(path string) (bool, error) {
	return agy.WriterHold(path)
}
func (agyAgent) RecoveryRewriteData(agentstate.Manifest) (json.RawMessage, error) {
	return nil, fmt.Errorf("%w：Antigravity 原生状态包不支持纯文本恢复校验（见 ADR-0008）", agentstate.ErrUnsupported)
}
func (agyAgent) TextOnlyRecordType(string) bool { return false }
func (agyAgent) HomeFiles() []string            { return nil }

func (agyAgent) HandoffSource(cfg AgentConfig, deps HandoffDeps) handoffadapter.SourceRole {
	return handoffadapter.NewAgySource(
		handoffadapter.SourceConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Antigravity", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Engine: deps.Engine, Upload: deps.Upload,
		},
		handoffadapter.AgyConfig{
			DataDir: deps.DataDir, Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}

func (agyAgent) HandoffTarget(cfg AgentConfig, deps HandoffDeps) handoffadapter.TargetRole {
	return handoffadapter.NewAgyTarget(
		handoffadapter.TargetConfig{
			DeviceConfig: handoffadapter.DeviceConfig{
				DataDir: deps.DataDir, Display: "Antigravity", Token: deps.Token,
				Environ: deps.Environ, Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
			},
			Download: deps.Download,
		},
		handoffadapter.AgyConfig{
			DataDir: deps.DataDir, Bin: cfg.Bin, Home: cfg.Home, Environ: deps.Environ,
			Timeout: deps.Timeout, MaxOutput: deps.MaxOutput,
		},
	)
}
