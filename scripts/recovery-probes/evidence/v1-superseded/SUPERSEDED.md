# v1 evidence (superseded)

Produced by the first version of the probes. Kept for provenance. Do not cite these as current results.

- `codex-offline-matrix.json`: the Codex cases were checked only by our own parser (`local_structural`), with plain legacy records and no native decoder. It is not native evidence. Its negative-cycle case failed for an invalid offset, not for a cycle.
- `codex-live-gate-0.164.0-windows.json`: the login gate treated the non-zero exit of `codex login status` as a check failure. The CLI exits 1 for "Not logged in".
- `claude-offline-matrix.json`: basic profile, decoder checks only.
- `claude-live-2.1.317-windows.json`: basic profile. Companions were fixtures, but the report did not label them. The omit-main case was not attempted natively, so it shows nothing about native behavior.
