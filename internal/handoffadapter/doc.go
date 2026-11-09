// Package handoffadapter implements the device-side Agent handoff adapters.
//
// It owns the shared summary and target-creation pipelines plus the
// Agent-specific native seam they call. Each pipeline enforces the same safety
// order for every Agent: a local target receipt is checked before any download
// or home lookup, the source cut is restored into an isolated home, the first
// user message is proven to be the injection, and failures are classified once
// before they reach the handoff engine.
//
// The package is composed by app only. It may import domain modules, the
// handoff engine ports and native Agent packages; it never imports storage or
// transport, and the engines never import it.
package handoffadapter
