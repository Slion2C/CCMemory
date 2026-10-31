//go:build windows

package terminal

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/term"
)

// openConsole attaches the worker to the console window created for it by the
// service. Go starts the worker with STARTF_USESTDHANDLES, so its inherited
// standard handles are not the new console; CONIN$ / CONOUT$ are.
func openConsole() (io.Reader, io.Writer, func(), error) {
	in, inErr := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if inErr != nil {
		return nil, nil, nil, fmt.Errorf("无法打开原生终端输入（CONIN$）：%w", inErr)
	}
	out, outErr := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if outErr != nil {
		_ = in.Close()
		return nil, nil, nil, fmt.Errorf("无法打开原生终端输出（CONOUT$）：%w", outErr)
	}
	// CONIN$/CONOUT$ can be NUL or a pipe when the worker was started without a
	// native console; refusing early turns that into a readable failure instead
	// of a window that silently shows nothing.
	if !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
		_ = in.Close()
		_ = out.Close()
		return nil, nil, nil, fmt.Errorf("当前进程没有可交互的原生终端窗口")
	}

	restore := func() {}
	if old, err := term.MakeRaw(int(in.Fd())); err == nil {
		restore = func() { _ = term.Restore(int(in.Fd()), old) }
	}
	// The input goroutine is parked in ReadConsole on CONIN$ for the whole
	// lifetime; closing that handle here makes teardown block until the read is
	// cancelled, which never happens for a console. The worker process exits
	// immediately after this function returns, so the OS closes both handles;
	// only the console mode needs restoring.
	cleanup := func() { restore() }
	return in, out, cleanup, nil
}
