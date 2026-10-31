//go:build !windows

package terminal

import (
	"io"
	"os"

	"golang.org/x/term"
)

// openConsole uses the process streams on systems where the worker is started
// in a terminal rather than a dedicated native console.
func openConsole() (io.Reader, io.Writer, func(), error) {
	restore := func() {}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		if old, err := term.MakeRaw(int(os.Stdin.Fd())); err == nil {
			restore = func() { _ = term.Restore(int(os.Stdin.Fd()), old) }
		}
	}
	return os.Stdin, os.Stdout, restore, nil
}
