// Package app is the composition root. It resolves configuration and wires
// storage, Agent adapters and transport for the local, hub, runner and verify
// modes, owns their lifecycle, and delegates every workflow to an engine or
// capability module instead of implementing rules itself.
package app
