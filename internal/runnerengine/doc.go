// Package runnerengine owns one Runner lifecycle on a device: pairing and the
// control connection, workspace discovery, ProtocolRunner wiring, the live
// upload worker, native restore and the local runner-stop service.
//
// It is composed by internal/app. It may import core, agents, storage and
// transport packages, but it must not import internal/app, and it must not
// import internal/checkpointengine: checkpoint capabilities arrive through a
// consumer-side port in Options.
package runnerengine
