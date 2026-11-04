//go:build !windows

package worker

// On Linux the parent places the worker in its own user/PID namespace before
// exec, and Run checks that it is namespace init. No boundary is created here:
// doing so after an Agent exists would leave an unsupervised startup window.
var protectWorker = func() error { return nil }
