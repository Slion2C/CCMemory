# Terminal input contract

The browser Ctrl+C button sends the single byte `0x03` through the same
WebSocket/worker/PTY input path as a terminal key. It is not a process-kill or
out-of-band signal RPC. The Agent owns how that key is interpreted:

- A cooked Windows console with `ENABLE_PROCESSED_INPUT` may translate it into
  a console interrupt. Its signal handler and Ctrl+C-ignore state determine the
  response. A pending console read can end with EOF even when no handler runs.
- A raw/VT-input TUI receives `0x03` and handles the key itself. It may cancel an
  operation, leave input active, or exit according to its own behavior.

The worker does not override the Agent's console modes or force a signal. A
terminal screenshot alone does not establish which of these paths executed.

## Windows fixture regression (2026-11-05)

The previous Go and Node cooked fixtures assumed `signal.Notify` / `SIGINT`
registration cleared an inherited Windows Ctrl+C-ignore flag. It does not.
The Go fixture also announced readiness before signal registration. Under a
hidden launcher inheriting ignore, `0x03` aborted the cooked read, the fake
returned/PASSed, and no interrupt marker appeared.

An isolated go-pty v0.2.3 subprocess matrix reproduces the distinction without
models, credentials, real Agent processes or visible console windows:

| Parent ignore | Child new process group | Child explicit reset | SIGINT |
| --- | --- | --- | --- |
| off | off | off | yes |
| on | off | off | no |
| either | on | off | no |
| either | either | on | yes |

The default input mode was `0x1f7` (processed input already enabled). Clearing
processed/line/echo input (`0x1f0`), also with VT input (`0x3f0`), delivered the
literal byte `03` and subsequent input for every parent/group combination.
Thus neither "ConPTY never produces an interrupt" nor "Ctrl+C requires
GenerateConsoleCtrlEvent" describes this failure.

The cooked Go fake now explicitly resets only its own ignore state, registers
its handler before READY, and requires the interrupt before clean exit. A
separate raw Go fixture verifies the original `03` byte plus later Chinese,
multiline input and clean exit through the production worker bridge. Browser
fixtures explicitly use raw TUI input and retain their cancellation and
post-interrupt liveness assertions. Production launch/input code is unchanged.

These tests establish terminal transport and synthetic Agent behavior only;
they do not establish native Codex/Claude resume fidelity or their live
interruption behavior.
