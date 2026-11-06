// Package checkpointengine owns the device-side checkpoint lifecycle: native
// and code capture, publish, restore, retire and reclaim.
//
// It is composed by internal/app. It may import core, agents, storage and
// transport packages, but it must not import internal/app, and it must not
// import internal/runnerengine. The Git-workspace snapshot is preferred; a
// code bundle is attached only when the checkpoint is native-only.
package checkpointengine
