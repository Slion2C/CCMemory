// Package terminal registers launches, arbitrates the per-session lock and
// reports launch state. The single PTY and the Agent process belong to the
// platform-specific worker in terminal/worker, which runs as its own process.
package terminal
