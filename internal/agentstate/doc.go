// Package agentstate exports and restores an Agent's native session files as a
// manifest plus content-addressed objects. A restore rewrites only the cwd
// fields that must move and keeps every other byte; the engine validates and
// plans first, then writes atomically, and never starts an Agent process.
package agentstate
