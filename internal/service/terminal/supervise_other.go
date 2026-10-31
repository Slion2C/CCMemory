//go:build !windows

package terminal

// protectWorker is a no-op outside Windows. M1.0 is Windows-first: the
// POSIX equivalent (process groups plus a subreaper) is out of scope, but the
// call site and the "refuse to start when supervision is unavailable" contract
// stay identical so worker.go never branches on GOOS.
var protectWorker = func() error { return nil }
