# Hidden Runner shutdown

Use `agentrepo runner-stop --data-dir <runner-data-dir>` to request shutdown of
one hidden Runner. It never signals a PID and never acts on local-mode Agents.
The command waits up to 45 seconds and prints only `stopped` or
`already-stopped` on confirmed success. An unreachable endpoint without matching
durable proof is an error, not permission to terminate another process.

The Runner holds the data-directory lock while publishing a random-instance
control record at `runner/control.json`. This file contains a random loopback
port and bearer secret; keep the entire data directory private. Neither value
is logged or printed. Only authenticated POST requests from loopback, with the
exact Host and no Origin, trigger cancellation. Redirects are never followed.
Each startup overwrites `runner/exit.json` with the new instance's `running`
state, fencing old exit records. A stale endpoint can be considered stopped
only with the matching stopped exit record and a free data-directory lock.

Shutdown ends the command loop (no further Run admission), cancels and joins
live upload and terminal streams, then cancels and joins capture. Protocol-owned
processes are paused and stopped through their retained supervisor handles;
verified zero-process results are durably saved before network calls. Only a
clean local result writes `runner/stopped-runtime.json` and allows runtime
release. Failed verification, unjoined workers, or failed durable writes do not
produce a clean runtime proof. Executor supervisor handles close last.

Hub failures do not erase local stop evidence. A subsequent Runner replays
receipts and releases the old runtime before registering a new generation.
`runner/exit.json` is the durable lifecycle exit log (instance/status/time,
no secrets); `runner/protocol-runs/*.json` holds actual process evidence.
A command timeout means confirmation is pending, not that a process was killed.
If a successor wins the lock race, its new control instance confirms that the
original Runner relinquished the directory; the old request is never sent to
the successor. Permanent control-file cleanup errors are returned, with the
matching durable exit retained for a later idempotent query.

All tests use temporary data directories, fake credentials and simulated
processes; they do not establish two-device or real-model acceptance.
