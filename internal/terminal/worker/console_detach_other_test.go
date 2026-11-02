//go:build !windows

package worker

// detachFromConsole is a no-op outside Windows; the crash test that needs it is
// Windows-only.
func detachFromConsole() error { return nil }
