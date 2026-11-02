// Package gitmeta probes local Git metadata without modifying repository files
// or accessing the network. Repository identity rules belong to sessions; app
// injects this filesystem and subprocess implementation into local and runner scans.
package gitmeta
