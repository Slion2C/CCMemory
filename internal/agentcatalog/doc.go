// Package agentcatalog is the single Agent catalogue: identity, display name,
// default home, native executables, transcript/state adapters, probe facts and
// handoff adapter construction.
//
// Adding an Agent means adding one file implementing Agent and appending it to
// DefaultAgents. No app, CLI, engine, lineage or terminal package should learn
// the new name. app is the composition root; cmd may read Config; engines
// receive the narrow ports they need.
package agentcatalog
