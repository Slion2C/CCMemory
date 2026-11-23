package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Parse source rather than go list so Windows/Unix build tags are both checked.
// Integration tests may import adapters; production code may not import test fixtures.
func TestProductionDependencies(t *testing.T) {
	_, here, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(here), "..", ".."))
	graph := map[string]map[string]bool{}
	// handoffhub is the Hub-side use-case module: it composes handoff with its
	// ports and must stay free of storage, transport and Agent implementations.
	core := map[string]bool{"sessions": true, "auth": true, "devices": true, "content": true, "agentstate": true, "terminal": true, "runner": true, "handoff": true, "handoffhub": true}
	legacy := map[string]bool{"service": true, "repository": true, "handler": true, "mode": true, "model": true, "atomicfile": true, "adapters": true}
	// Orchestration engines may see core, agents, storage and transport, but only
	// the composition root may import them, and they never import each other.
	orchestration := map[string]bool{"runnerengine": true, "checkpointengine": true, "handoffengine": true}
	// Adapter modules implement engine ports with concrete Agents. Only app may
	// import them; they may import the engine they implement but never storage,
	// transport, the Hub use-case module or a sibling engine.
	adapterModules := map[string]bool{"handoffadapter": true}
	// The Agent catalogue is a closed compile-time directory. app and the CLI
	// may read it; engines get narrow ports instead and never import it.
	catalogModules := map[string]bool{"agentcatalog": true}
	// The legacy execution presentation is quarantined to these compatibility
	// files until its HTTP window closes.
	legacyExecutionFiles := map[string]bool{
		"internal/app/execution.go":                      true,
		"internal/execution/execution.go":                true,
		"internal/execution/projection/projection.go":    true,
		"internal/execution/input.go":                    true,
		"internal/execution/transfer.go":                 true,
		"internal/app/transfer.go":                       true,
		"internal/runner/execution.go":                   true,
		"internal/sessions/execution.go":                 true,
		"internal/sessions/input.go":                     true,
		"internal/sessions/transfer.go":                  true,
		"internal/storage/sqlite/execution.go":           true,
		"internal/storage/sqlite/execution_migration.go": true,
		"internal/storage/sqlite/execution_view.go":      true,
		"internal/transport/httpapi/execution.go":        true,
		"internal/transport/httpapi/remote_terminal.go":  true,
		"internal/transport/httpapi/approvals.go":        true,
		"internal/transport/hubclient/execution.go":      true,
	}
	peripheral := func(pkg string) bool {
		return strings.HasPrefix(pkg, "internal/transport/") || strings.HasPrefix(pkg, "internal/storage/")
	}
	for _, base := range []string{"internal", "cmd", "web"} {
		err := filepath.WalkDir(filepath.Join(root, base), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "node_modules" || entry.Name() == "dist" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			pkg := filepath.ToSlash(filepath.Dir(rel))
			if strings.HasPrefix(pkg, "internal/testsupport") {
				return nil
			}
			parts := strings.Split(pkg, "/")
			if len(parts) > 1 && parts[0] == "internal" && legacy[parts[1]] {
				t.Errorf("obsolete package: %s", pkg)
			}
			business := len(parts) > 1 && parts[0] == "internal" && core[parts[1]] && !strings.HasPrefix(pkg, "internal/terminal/worker")
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			// The legacy execution presentation must not spread beyond its
			// compatibility files while the HTTP window is open.
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			if strings.Contains(string(raw), "ExecutionView") && !legacyExecutionFiles[rel] {
				t.Errorf("legacy execution type used outside compatibility files: %s", rel)
			}
			if graph[pkg] == nil {
				graph[pkg] = map[string]bool{}
			}
			for _, spec := range file.Imports {
				imp, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				dep := strings.TrimPrefix(imp, "agentrepo/")
				if strings.HasPrefix(imp, "agentrepo/") {
					graph[pkg][dep] = true
				}
				bad := strings.HasPrefix(dep, "internal/testsupport")
				dp := strings.Split(dep, "/")
				if len(dp) > 1 && dp[0] == "internal" {
					bad = bad || legacy[dp[1]]
				}
				// Only the composition root may import an orchestration engine.
				// An adapter module may import the one engine it implements.
				// Engines never import each other or app.
				if len(dp) > 1 && dp[0] == "internal" && orchestration[dp[1]] && pkg != "internal/app" &&
					!(len(parts) > 1 && adapterModules[parts[1]] && dp[1] == "handoffengine") {
					bad = true
				}
				if len(parts) > 1 && parts[0] == "internal" && orchestration[parts[1]] && dep == "internal/app" {
					bad = true
				}
				// Adapter modules are assembled by app only and stay free of
				// storage, transport, the Hub use-case module and sibling engines.
				if len(dp) > 1 && dp[0] == "internal" && adapterModules[dp[1]] && pkg != "internal/app" && pkg != "internal/agentcatalog" {
					bad = true
				}
				if len(parts) > 1 && parts[0] == "internal" && adapterModules[parts[1]] {
					bad = bad || dep == "internal/app" || peripheral(dep) || dep == "internal/handoffhub" ||
						dep == "internal/runnerengine" || dep == "internal/checkpointengine"
				}
				// Only the composition root and the CLI may read the Agent catalogue.
				if len(dp) > 1 && dp[0] == "internal" && catalogModules[dp[1]] && pkg != "internal/app" && pkg != "cmd/agentrepo" {
					bad = true
				}
				if len(parts) > 1 && parts[0] == "internal" && catalogModules[parts[1]] {
					bad = bad || dep == "internal/app" || peripheral(dep) || dep == "internal/handoffhub" ||
						dep == "internal/runnerengine" || dep == "internal/checkpointengine" ||
						dep == "internal/handoffengine"
				}
				// The handoff engine gets every external capability through an
				// app-injected port: no storage, transport or sibling engine.
				if pkg == "internal/handoffengine" &&
					(strings.HasPrefix(dep, "internal/storage/") || strings.HasPrefix(dep, "internal/transport/") ||
						dep == "internal/runnerengine" || dep == "internal/checkpointengine" ||
						dep == "internal/handoffhub" || dep == "internal/app") {
					bad = true
				}
				if business {
					bad = bad || dep == "internal/app" || peripheral(dep) || strings.HasPrefix(dep, "internal/terminal/worker")
					// agentstate is a core package, not an Agent implementation.
					// A bare "internal/agents" prefix also matches it, so the
					// ban names the directory exactly.
					bad = bad || ((dep == "internal/agents" || strings.HasPrefix(dep, "internal/agents/")) && dep != "internal/agents/command")
					bad = bad || imp == "database/sql" || strings.HasPrefix(imp, "net/http") || strings.Contains(imp, "websocket") || strings.Contains(imp, "sqlite")
				}
				// Wire types and low-level file/lock helpers cannot assemble services.
				if strings.HasPrefix(pkg, "internal/protocol/") || strings.HasPrefix(pkg, "internal/platform/") {
					bad = bad || dep == "internal/app" || peripheral(dep)
				}
				if peripheral(pkg) || strings.HasPrefix(pkg, "internal/agents/") {
					bad = bad || dep == "internal/app"
				}
				// Network handlers/clients receive capabilities from app, rather than
				// opening stores. Storage does not call the network or select Agents.
				if strings.HasPrefix(pkg, "internal/transport/") {
					bad = bad || strings.HasPrefix(dep, "internal/storage/")
				}
				if strings.HasPrefix(pkg, "internal/storage/") {
					bad = bad || strings.HasPrefix(dep, "internal/transport/") || strings.HasPrefix(dep, "internal/agents/") || dep == "internal/agents"
				}
				if bad {
					t.Errorf("forbidden production dependency: %s -> %s", rel, imp)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Check the union of platform-specific dependencies, not only the host build.
	state := map[string]int{}
	var visit func(string)
	visit = func(pkg string) {
		if state[pkg] == 1 {
			t.Errorf("production dependency cycle at %s", pkg)
			return
		}
		if state[pkg] == 2 {
			return
		}
		state[pkg] = 1
		for dep := range graph[pkg] {
			visit(dep)
		}
		state[pkg] = 2
	}
	for pkg := range graph {
		visit(pkg)
	}
}

// TestAgentNamesStayInCatalogue ensures concrete Agent names and concrete Agent
// package imports stay confined to the Agent implementations, catalogue,
// handoff adapter, test helpers, and the legacy-flag bridge.
func TestAgentNamesStayInCatalogue(t *testing.T) {
	_, here, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(here), "..", ".."))
	allowedFile := func(rel string) bool {
		return strings.HasPrefix(rel, "internal/agents/") ||
			strings.HasPrefix(rel, "internal/agentcatalog/") ||
			strings.HasPrefix(rel, "internal/handoffadapter/") ||
			strings.HasPrefix(rel, "internal/testsupport/") ||
			rel == "internal/app/agent_catalog.go"
	}
	fset := token.NewFileSet()
	for _, base := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, base), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "node_modules" || entry.Name() == "dist" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if allowedFile(rel) {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			for _, spec := range file.Imports {
				imp, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				if strings.HasPrefix(imp, "agentrepo/internal/agents/") && imp != "agentrepo/internal/agents/command" {
					pos := fset.Position(spec.Pos())
					t.Errorf("%s:%d: forbidden concrete agent import %q", rel, pos.Line, imp)
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				val, err := strconv.Unquote(lit.Value)
				if err == nil && (val == "claude" || val == "codex") {
					pos := fset.Position(lit.Pos())
					t.Errorf("%s:%d: forbidden agent name literal %q outside catalogue", rel, pos.Line, val)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
