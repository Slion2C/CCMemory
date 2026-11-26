# Live sender channel diagnostics

The Runner persists diagnostic JSON under `runner/live/status-<sha256(lineage)>.json`.
The local file remains an internal sampled diagnostic. The Hub exposes a
separate authenticated sampled view and a two-channel UI card, not real-time telemetry.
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
When the opt-in projection channel is disabled (the default), its report stays
`pending: none`, `hasMore: false` and its outbox is not read: a leftover envelope
from an older run must not describe work this Runner will not do. A stale
projection error and `lastAck` from before the channel was switched off are
dropped on the next pass for the same reason.

The local `status-*.json` document also keeps a `canonical` row (pending,
`hasMore`, error, `errorOrigin`). It never reaches the wire, so `live-status/v1`
stays compatible. A canonical failure that blocks delta planning is mirrored on
the delta row for operator visibility, but it is marked with
`errorOrigin: "canonical"`: only a successful canonical step (or “nothing left to
send”) clears it, and a delta's own error with the same text is never cleared by
canonical recovery. Idle and preparation-yield passes leave an unresolved
canonical error in place, and they do not rewrite the status document at all.

Diagnostic read/write errors are logged separately and never veto or roll back a
successful sender ACK. Pre-source lookup/stat failures are logged per lineage as
`live source unavailable` and are not attributed to a channel. Scheduler-level
failures log one pause/resume line (scope `调度`); per-channel pause labels are
not used. The scheduling order and authority checks are unchanged; this change makes
no new throughput or cross-channel budget fairness guarantee.

## Hub reporting and UI

`live.status.report` uses device authentication, current runtime generation,
repository scope, the current unexpired lease claim and bound physical copy.
Diagnostics do not refresh leases or update canonical history/live heads/READY.
The Hub stores only the latest report per lineage, bound to the full claim.
Same-sequence identical retry returns the original receipt and does not refresh
`receivedAt`; old sequence or conflicting content is rejected. Authorization is
checked before replay. The Runner has one durable pending request and attempts at
most once per fence every 30 seconds, including state changes and retry/restart.
Diagnostic traffic has its own 4 KiB accepted-request cap and is not charged to
the history upload budget. The shared actions endpoint still has its existing
1 MiB bounded decoder: 4 KiB is an acceptance cap, not a predecode memory bound.
Unknown JSON fields are rejected. Errors cross the wire only as fixed enums;
raw error text and native paths remain local. Baseline IDs must already exist
in authorized checkpoint state (existing checkpoint IDs are not newly redacted).

`GET /api/hub/protocol/lineages/{id}/live-status` applies repository authorization
and returns only the current lease claim's report, plus Hub accepted live heads.
Freshness uses server receipt time (90 seconds); sender observation older than
five minutes can only downgrade to stale, never upgrade freshness. Future sender
times above five minutes are rejected. UI labels sender sample/ACK times as
selfreported and distinguishes sender ACK bytes from Hub accepted bytes. Backlog
is unknown for stale/missing reports, mismatched generation/baseline, source
rewrite below ACK or source below Hub accepted head. It never comes from page
pagination `hasMore`. The UI adds no execution or recovery permissions.
