# Live sender channel diagnostics

The Runner persists diagnostic JSON under `runner/live/status-<sha256(lineage)>.json`.
This is an internal sampled diagnostic, not a new user-facing real-time status API.
It does not grant canonical-history or recoverability authority.

Projection and delta each report `pending`, `lastAck`, `ackOffset`, `sourceOffset`,
`generation`, `hasMore` and `error`. Projection is baseline-independent; delta
still requires a committed native baseline. `pending` is `none`,
`unacknowledged` (a persisted sender task), or `baseline-required` for delta.
`sourceOffset` is the sampled native file size. `hasMore` means source bytes remain
beyond the acknowledged offset or a persisted task is pending. An incomplete final
JSONL record may keep this true until the record is completed. It has no relation
to the Hub live-items API's `page.hasMore`, which only describes pagination.
Projection generation comes from its durable cursor (`generationKnown: true`).
Delta has no projection-style generation (`generationKnown: false`); its acknowledged
`baselineId` tracks delta rebase, including rebases to smaller offsets. Before a published delta baseline, delta `ackOffset`
is zero rather than mislabeling a locally seeded baseline cursor as a live ACK.

A new `lastAck` timestamp is written only when a durable acknowledged cursor or
projection generation advances during the current pass. Existing cursor files on
restart do not invent a historical timestamp. An idle successful tick does not
clear a prior channel error or log recovery. A channel recovery is logged only
when its ACK advances and that channel has no current error. Missing delta
baseline reports only delta pending; it never labels projection as paused.

Diagnostic read/write errors are logged separately and never veto or roll back a
successful sender ACK. Pre-source lookup/stat failures continue to return through
the existing syncLease error path; they are not attributed to a fabricated channel.
The legacy pause/resume helpers remain for compatibility but tick does not call
them. The scheduling order and authority checks are unchanged; this change makes
no new throughput or cross-channel budget fairness guarantee.
