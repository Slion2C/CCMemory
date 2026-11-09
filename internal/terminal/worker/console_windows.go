//go:build windows

package worker

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/windows"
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

	restore := []func(){}
	if undo, err := prepareNativeConsole(int(out.Fd())); err == nil {
		restore = append(restore, undo)
	}
	if old, err := term.MakeRaw(int(in.Fd())); err == nil {
		restore = append(restore, func() { _ = term.Restore(int(in.Fd()), old) })
	}
	// The input goroutine is parked in ReadConsole on CONIN$ for the whole
	// lifetime; closing that handle here makes teardown block until the read is
	// cancelled, which never happens for a console. The worker process exits
	// immediately after this function returns, so the OS closes both handles;
	// only the console modes need restoring.
	cleanup := func() {
		for i := len(restore) - 1; i >= 0; i-- {
			restore[i]()
		}
	}
	return in, out, cleanup, nil
}

// consoleUTF8 is the UTF-8 code page. The window inherits the system code page,
// which mangles the Agent's non-ASCII output (and any Chinese in a title) on a
// Chinese Windows install.
const consoleUTF8 = 65001

// prepareNativeConsole makes the console understand what an Agent TUI emits:
// virtual-terminal processing so ANSI/OSC sequences are interpreted instead of
// printed literally, and a UTF-8 code page so CJK output is readable. It returns
// an undo function; a console that refuses either call keeps the old behaviour.
func prepareNativeConsole(fd int) (func(), error) {
	handle := windows.Handle(fd)
	undo := []func(){}

	if outCP, err := windows.GetConsoleOutputCP(); err == nil && outCP != consoleUTF8 {
		if err := windows.SetConsoleOutputCP(consoleUTF8); err == nil {
			previous := outCP
			undo = append(undo, func() { _ = windows.SetConsoleOutputCP(previous) })
		}
	}
	if inCP, err := windows.GetConsoleCP(); err == nil && inCP != consoleUTF8 {
		if err := windows.SetConsoleCP(consoleUTF8); err == nil {
			previous := inCP
			undo = append(undo, func() { _ = windows.SetConsoleCP(previous) })
		}
	}

	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return func() {}, err
	}
	// ENABLE_PROCESSED_OUTPUT keeps CR/LF handling; VT processing is what turns
	// ESC ] 0 ; … BEL into a window title and ESC [ ? 25 h back into nothing.
	next := mode | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if next != mode {
		if err := windows.SetConsoleMode(handle, next); err != nil {
			return collapseUndo(undo), err
		}
		undo = append(undo, func() { _ = windows.SetConsoleMode(handle, mode) })
	}
	if len(undo) == 0 {
		return func() {}, nil
	}
	return collapseUndo(undo), nil
}

func collapseUndo(steps []func()) func() {
	return func() {
		for i := len(steps) - 1; i >= 0; i-- {
			steps[i]()
		}
	}
}
