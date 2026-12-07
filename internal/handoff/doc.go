// Package handoff holds the pure cross-Agent handoff state machine: failure
// codes, retry plans, the summary structure and the prompt that produces it. It
// touches neither storage nor Agent processes, so the rules can be tested alone.
package handoff
