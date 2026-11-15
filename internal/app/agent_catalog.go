package app

import (
	"fmt"
	"path/filepath"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	command "agentrepo/internal/agents/command"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
)

// mergedAgentConfig folds the legacy per-Agent fields into the generic
// catalogue configuration. Generic entries win; legacy fields only fill gaps,
// so existing scripts and tests keep working without becoming a second
// authority.
func (c Config) mergedAgentConfig() agentcatalog.Config {
	cfg := c.AgentCatalog
	if cfg.Agents == nil {
		cfg.Agents = map[string]agentcatalog.AgentConfig{}
	}
	merge := func(name, home, bin string) {
		current := cfg.Get(name)
		if current.Home == "" {
			current.Home = home
		}
		if current.Bin == "" {
			current.Bin = bin
		}
		if current.Home != "" || current.Bin != "" {
			cfg.Set(name, current.Home, current.Bin)
		}
	}
	merge(claude.Agent, c.ClaudeHome, c.ClaudeBin)
	merge(codex.CodexAgent, c.CodexHome, c.CodexBin)
	return cfg
}

// agentCatalog returns the catalogue built by Run, or a fresh one for tests and
// helper calls that never went through Run.
func (c Config) agentCatalog() *agentcatalog.Catalog {
	if c.catalog != nil {
		return c.catalog
	}
	return agentcatalog.New(c.mergedAgentConfig(), nil)
}

// launchAdapter gives the terminal manager one Agent's resume arguments from its
// transcript adapter and its executable descriptor from its state adapter.
type launchAdapter struct {
	sessions.TranscriptAdapter
	cli command.CLI
}

func (a launchAdapter) CLI() command.CLI { return a.cli }

func (a launchAdapter) ValidSessionID(id string) bool {
	return sessions.ValidSessionIDFor(a.TranscriptAdapter, id)
}

// commandAdapters returns each Agent's terminal command adapter.
func (c Config) commandAdapters() []terminal.CommandAdapter {
	catalog := c.agentCatalog()
	out := make([]terminal.CommandAdapter, 0, len(catalog.Agents()))
	for _, agent := range catalog.Agents() {
		out = append(out, launchAdapter{TranscriptAdapter: agent.Transcript(), cli: agent.State().CLI()})
	}
	return out
}

// configureTerminal fills the launch registry from the catalogue.
func (c Config) configureTerminal(manager *terminal.Manager) {
	catalog := c.agentCatalog()
	for _, agent := range catalog.Agents() {
		manager.Executables[agent.Name()] = catalog.Executable(agent.Name())
	}
}

// buildAgentCatalog validates that every configured name is in the closed
// compile-time catalogue.
func (c Config) buildAgentCatalog() (*agentcatalog.Catalog, error) {
	cfg := c.mergedAgentConfig()
	catalog := agentcatalog.New(cfg, nil)
	for name := range cfg.Agents {
		if !catalog.Supported(name) {
			return nil, fmt.Errorf("不支持的 Agent：%s", name)
		}
	}
	return catalog, nil
}

// absolutizeAgentPaths resolves legacy and generic Agent paths once, before any
// catalogue or engine is built.
func (c *Config) absolutizeAgentPaths() error {
	for name, entry := range c.AgentCatalog.Agents {
		for _, value := range []*string{&entry.Home, &entry.Bin} {
			if *value == "" {
				continue
			}
			abs, err := filepath.Abs(*value)
			if err != nil {
				return err
			}
			*value = abs
		}
		c.AgentCatalog.Set(name, entry.Home, entry.Bin)
	}
	for _, dir := range []*string{&c.CodexHome, &c.ClaudeHome, &c.CodexBin, &c.ClaudeBin} {
		if *dir == "" {
			continue
		}
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		*dir = abs
	}
	return nil
}
