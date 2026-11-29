# The progress report contract

The progress snapshot is the machine-readable observation a caller receives when it polls a
running schema change. It is the one JSON shape an operator or orchestrator consumes to
display or act on execution progress. This document is the contract: the fields, the closed
vocabularies, and the behavior required of a consumer. The Go source of truth is
`pkg/progress`; `TestSnapshotJSONShape`, `TestSnapshotJSONShapeForACopyStep`,
`TestSnapshotJSONShapeForAChecksumStep` and `TestSnapshotJSONShapeForACatchUpStep` pin the
exact keys, including the four examples at the end of this page.

## Obtaining progress

A caller builds one `*progress.Tracker` per call (`progress.NewTracker`), hands it to the
front door as `migrate.Options.Progress`, and polls `Tracker.Progress` from its own goroutine
while `migrate.Run` or `migrate.RunDesired` blocks. The front door owns the tracker's
lifecycle — it calls `Start` and `Finish` — so the caller never does:

- **The steps are the statements the call runs.** `Run` reports a run of one step; `RunDesired`
  reports one step per planned statement, so `step` / `total_steps` is "planned statement N of
  M". The tracker stays `pending` while `RunDesired` derives its plan, then runs with
  operation `admitting` while the front door gates, resolves, routes, and preflights, until the
  statement executes.
- **The detail is what executes now, within the step.** A safer sequence reports each of its
  statements under the step in turn, with its own operation and SQL (a concurrent index build
  with the server's build counters); a copy-and-swap reports its `copy`, a live run's
  `catch-up`, and its `checksum` pass under the step, each with its engine-measured counters.
  Each of these restarts the step's clock, so `step_elapsed_ns` times the operation in flight.
- **The terminal phase is the call's outcome.** `finished` when the call returns an executed
  outcome without an error, `failed` otherwise — a refusal included, since nothing it was asked
  to run executed.

The executor's `*WithProgress` entry points and the per-step `Tracker` fields of the copier,
the checksum verifier and the catch-up remain for a caller that drives those packages
directly; a front-door caller sets `Options.Progress` and leaves
`Options.CopySwap.Copier.Tracker` nil, which the front door enforces.

## Versioning: `format_version`

Every snapshot carries `format_version`. A consumer that does not recognize the version must
**reject the snapshot** — never guess at field semantics. The version covers more than the
field shape: the closed vocabularies below (phases, operations) are pinned to it. Adding a
phase or operation value is a contract change and bumps `format_version`, even if no field
is added or renamed.

Adding a field bumps `format_version` so a strict consumer can detect the new shape from the
version. The current version is **9**: version 2 added `detail.statement`; version 3 added
`detail.current_locker_pid`, `work.lockers_total`, and `work.lockers_done`; version 4 added
the `copy` operation and split `work` into two counter families — the server-observed build
counters and the engine-measured copy counters (`rows_*`, `bytes_*`) — selected by
`detail.operation`, so `work` is no longer a signal that a concurrent index build is running;
version 5 added the `checksum` operation and its engine-measured counter family
(`chunks_compared`, `rows_hashed`, `chunks_mismatched`, `chunks_repaired`, `chunks_reread`);
version 6 added the `catch-up` operation and its engine-measured counter family
(`changes_applied`, `changes_buffered`, `lag_bytes`); version 7 added `work.rows_to_hash` and the
derived `detail.percent` and `detail.eta_ns` (see [Percent and ETA](#percent-and-eta)); version
8 added `work.settle_rows_read` and changed nothing else, so a consumer of version 7 reads version 8 unchanged once it accepts the number; every operation's `work` carries the counter, `0` where it does not apply. Version 9 added `detail.lock_holder_wait` and changed nothing else.

The precision of `detail.percent` is not part of the version contract. Within version 8 it
went from one decimal place to two, and the running ceiling from 99.9 to 99.99, with no
version bump. A consumer reads `detail.percent` as a number below 100 and must not depend on
how many decimal places it carries.

The [plan report](plan-report.md), [lint report](lint-report.md), and
[suggest report](suggest-report.md) are separate contracts with their own `format_version`;
all version independently.

## Consumer behavior for unknown values

`phase` and `detail.operation` draw from the closed vocabularies below. A consumer that
meets a value it does not recognize must treat the execution's state as **unknown** — never
map it onto a known value and proceed. Progress is observational: an unknown value never
licenses a consumer to intervene in the change itself.

## Snapshot fields

| Field | Type | Presence | Meaning |
|---|---|---|---|
| `format_version` | int | always | Contract version; reject unknown versions. |
| `phase` | string | always | Overall execution phase (see Phases). |
| `step` | int | after the first step starts | 1-based position in a multi-step sequence. Absent before execution reaches step 1. |
| `total_steps` | int | after `Start` | Number of steps in the execution; `1` for single-statement entry points. It only grows during a run, for an execution that finds more steps while it runs (`Tracker.AddSteps`). For a partitioned index build it is an upper bound: a partition that already has its index attached takes no step, so a resumed run finishes with `step` below it. |
| `elapsed_ns` | int | always | Nanoseconds since execution started. For a terminal phase, **frozen** at the instant the outcome was recorded — a late poll reports the execution's duration, not the observation's age. |
| `step_elapsed_ns` | int | always | Nanoseconds since the current step started; frozen the same way at a terminal phase. |
| `detail` | object | always | The operation currently executing (below). |

## Detail fields

| Field | Type | Presence | Meaning |
|---|---|---|---|
| `operation` | string | once execution starts | The current operation's execution class (see Operations). |
| `statement` | string | after a step starts | The exact SQL string the executor executes for this step, after front-door qualification and canonicalization — not a display rendering. It remains present on terminal snapshots so an observer can identify the statement that produced the outcome. |
| `server_phase` | string | active concurrent build only | PostgreSQL's own phase string from `pg_stat_progress_create_index`, verbatim. |
| `active` | bool | always | Whether an operation is executing now. `false` with `phase: "running"` means a concurrent build's progress row has left the server view. |
| `attempt` | int | bounded retries only | The current attempt number when the executor is inside its bounded retry loop. |
| `current_locker_pid` | int | while waiting on a locker | PostgreSQL backend PID currently blocking the concurrent build; omitted when none is published. |
| `lock_holder_wait` | object | while the step waits outside the lock queue | A transaction has held a lock that reads or writes take on a table the step locks, so the step waits before requesting its own lock, rather than queueing every later reader and writer behind itself. `pid` is the holder's backend, `table` the schema-qualified table, `waited_ns` the wait so far, and `limit_ns` the longest the step waits before requesting its lock anyway. A copy-and-swap run reports its cutover's wait here too, on the step it is reported as. Omitted once the holder finishes or the wait ends. |
| `percent` | number | running `copy`, `checksum` or `concurrent-index-build` step with a known total | The current step's completion, `0` to `99.99`, two decimal places, derived at the poll from `work` — see [Percent and ETA](#percent-and-eta). Never `100`: the step ending is completion. Omitted when the total is unknown, so an absent `percent` means unknown and `0` means progress that rounds to zero; the `work` counters say whether any work has been done. |
| `eta_ns` | int | with `percent`, once the step has enough signal | Nanoseconds the current step is projected to take still, whole seconds, from its rate so far on the tracker's clock. Omitted whenever `percent` is, until the step has run 5 s and done 1% of its work, and once a counter has reached the estimate it is measured against. |
| `work` | object | measured work only | Present exactly when something measured the step's work — the server published a progress row for a concurrent build, or the engine reported the copy, checksum or catch-up step's counters; then **every** counter below is present, so a fresh build or an empty copy reports honest zeros rather than an empty object. Which counters mean anything is decided by `operation`, not by `work` being present — see [Work counters](#work-counters). |

`statement` is the SQL the engine is running for the step: for a native operation the
submitter's statement after qualification and canonicalization, for a `copy` step the
engine's own frozen chunk insert (the template with its `$1`/`$2` key bounds, not a chunk's
rendered values). Either way it is real SQL that reached the server, so a consumer rendering
it into a shared surface must clamp and escape it. A `checksum` step runs several frozen
statements per chunk, and a `catch-up` step several per flushed batch, so the orchestrator that
owns the step chooses what, if anything, to put in `statement`. The `migrate` front door puts
nothing there for any of the three copy-and-swap operations: none of them is one statement.

### Work counters

Four operations publish `work`, and each measures only its own counters; the other
operations' counters are `0`, never estimated. A consumer selects the counter family from
`detail.operation`, never from the presence of `work`: a present `work` says only that
something measured the step, and a consumer that reads its presence as "a concurrent index
build is running" will show a `copy` step as a build with zero blocks. Render the build
counters for `concurrent-index-build`, the copy counters for `copy`, the checksum counters
for `checksum`, the catch-up counters for `catch-up`, and nothing from `work` for an
operation you do not recognize.

**Server-observed** (`concurrent-index-build`): `blocks_done` / `blocks_total`,
`tuples_done` / `tuples_total`, and `lockers_done` / `lockers_total` come from
`pg_stat_progress_create_index`, read over the executor's reserved session.

**Engine-measured** (`copy`): `rows_copied` / `rows_total` and `bytes_copied` /
`bytes_total` come from the copy-and-swap row copy itself, which knows the rows it has landed
from the chunks it committed. The copy step is not a single server statement, so PostgreSQL
publishes no progress view for it; the tracker instead polls the engine's work source for
the step. Every counter is something the engine measured — a row count from committed chunks,
a size read from the catalog — never a projection; a counter the engine cannot measure stays
`0`. Native operations report no rows or bytes.

| Counter | Meaning |
| --- | --- |
| `rows_copied` | Rows this run's committed chunks inserted into the shadow: exact and monotone. A resumed run counts only its own rows, not those the earlier run landed below the watermark. |
| `rows_total` | The source's catalog row count (`pg_class.reltuples`) read once when the copy started; `0` for a table `ANALYZE` has never visited. A count, not a scan. |
| `bytes_copied` | The shadow's on-disk table size (`pg_table_size`: heap, TOAST, maps; no indexes) measured at the poll. |
| `bytes_total` | The source's on-disk table size, measured the same way at the same poll. |

The two tables differ in shape, so `bytes_copied` ends above or below `bytes_total` rather than
equal to it; a consumer that wants a rate derives it from two snapshots of `rows_copied` and
`elapsed_ns`. On a resumed run `rows_copied` / `rows_total` is this run's share of the source,
not the copy's completion: the rows the earlier run landed below the watermark are in the
shadow but not in this run's count, so the ratio ends short of `1`. Completion is the copy's
watermark reaching the top of the key space, which the engine reports as the step ending.

The size read runs in a read-only transaction of the copy's own, under the copy's
`lock_timeout` and `statement_timeout`: a poll queued behind a lock on either table ends at
that timeout whatever session defaults the caller's pool carries, so an observer never holds
the copy's stop path open.

**Engine-measured** (`checksum`): `chunks_compared`, `rows_hashed`, `rows_to_hash`,
`chunks_mismatched`, `chunks_repaired`, `chunks_reread` and `settle_rows_read` come from the
checksum pass itself, which cuts its own chunks and digests each one on both tables inside one
snapshot. The counters cover a whole
`Check`: the comparison that finds differing chunks and, under the `repair` policy, the recopy
and the reread that follow it, so a pass that spends most of its time repairing still shows
movement. They cover a whole `CheckLive` the same way — the pass that runs while the source is
written and the catch-up applies the stream to the shadow — where a chunk the comparison found
differing is read again once the catch-up has confirmed past the position it was read at, and
again for as long as it keeps changing, up to a stated bound. They are read from the pass's
memory — no catalog read, nothing for a poll to wait on — and reset to zero when a pass starts;
`rows_to_hash` is the one figure the pass reads from the catalog, once, in its own guarded
transaction before the first chunk. Native and `copy` operations report none of them.

| Counter | Meaning |
| --- | --- |
| `chunks_compared` | Chunks the comparison has digested on both sides; a digest counts when its transaction commits. The rereads of the repair phase are not in this count. |
| `rows_hashed` | Source rows those comparison digests covered. |
| `rows_to_hash` | The rows the comparison expects to hash: the source's catalog row count (`pg_class.reltuples`) read when the comparison starts — the same estimate the copy reports as `rows_total`, read again since the copy. `0` for a table `ANALYZE` has never visited. An estimate, not a scan: it counts the whole source even when the pass stops at a partial watermark, and drifts from the rows actually there as the source is written, so `rows_hashed` can end short of it or pass it. A comparison that runs again under `recopy` reads it afresh while `rows_hashed` keeps counting. |
| `chunks_mismatched` | Chunks the comparison found differing. Under `abort` this is the finding the pass returns with; under `repair` it is the number of chunks the recopy covers. In a live pass it counts every chunk the sweep found differing, whether or not it has settled since, so it is an upper bound on the divergences the pass will confirm: a chunk the stream had simply not reached yet is counted here and then settles clean. |
| `chunks_repaired` | Chunks whose recopy from the source has committed. Every differing chunk is recopied in one transaction, so this moves from `0` to `chunks_mismatched` at that commit. A chunk still differing at its reread stops the pass; it stays counted here because its recopy did commit. |
| `chunks_reread` | Chunks digested again in a fresh snapshot after the comparison. Under `Check` these are the repaired chunks reread after the recopy: it climbs from `0` towards `chunks_repaired` as the rereads commit, so `chunks_repaired − chunks_reread` is the repair phase's remaining work; a chunk that still differs at its reread is counted here before the pass stops on it. In a live pass every settling reread counts — of a chunk the sweep found differing, and of a repaired chunk after its recopy — and a settling reread reads every row of the chunk and judges it key by key, so the figure can exceed `chunks_mismatched` while the pass rereads a chunk some key of which keeps changing, and a pass that is still climbing here is waiting on the catch-up or on those keys to hold still. Each such reread costs about what the sweep's digest of the chunk did — the hash expression over every row of the chunk on both sides — and returns every row's key and hash rather than one aggregate, so on a busy table a live pass's read load beyond `rows_hashed` is the rows of its differing chunks, read once in the sweep and once per reread; `settle_rows_read` counts it. |
| `settle_rows_read` | Rows a live pass has read row by row to settle the chunks it found differing, both sides counted: the sweep's read of each differing chunk, in the snapshot that digested it, and every settling reread, of a differing chunk or of a repaired one after its recopy. A chunk of 1000 rows on each side that the sweep found differing and that took two rereads adds `3 × 2000 = 6000`. It is the settling's read load beyond the sweep's digests — `rows_hashed` counts the source side of every chunk once — so a figure climbing fast against `chunks_reread` says the rereads are of large chunks. It climbs on every settling, hot keys or not: `chunks_mismatched` holds still while the pass settles the chunks it holds, so the sign of keys that keep changing is `chunks_reread` outrunning `chunks_mismatched`, not this figure. `0` under `Check`, whose rereads are digests, not rows. |

A pass sizes its chunks from the time each one takes, so the chunk count is known only when
the pass ends; the comparison's completion is measured in rows instead, `rows_hashed` against
`rows_to_hash`, and like the copy's it is an estimate (see [Percent and ETA](#percent-and-eta)).
As with the copy, completion itself is the step ending. The `percent` covers the comparison
only: the repair phase of a `Check` has its own measure — once `chunks_repaired` has moved,
`chunks_reread` / `chunks_repaired` is the share of the rereads done — and a live pass has none
for its settling: how many rereads a chunk needs depends on how long its hot keys keep
changing, not on the pass.

The counters are the pass's, not the step's. Once the pass returns, `work` leaves the snapshot
with it: a terminal snapshot carries no `work`, and a poll that lands after the pass returned
and before the step ends carries none either. The pass's final figures — under `abort`, the
mismatches it found — are the `Report` or `Outcome` the pass returned to its caller, not the
last snapshot a poller happened to take.

**Engine-measured** (`catch-up`): `changes_applied`, `changes_buffered` and `lag_bytes` come
from the catch-up itself, which reads the decoded change stream into its buffer, drains the
buffer against the copy's position, flushes each batch into the shadow, and confirms to the
server what the shadow durably holds. They are read from the catch-up's memory as of the end
of its last cycle — no catalog read, nothing for a poll to wait on; the one database read
behind them, the server's write position for `lag_bytes`, is the catch-up's own, taken as
each cycle ends. Native, `copy` and `checksum` operations report none of them.

| Counter | Meaning |
| --- | --- |
| `changes_applied` | Images and delete markers committed flushes have written to the shadow: exact and monotone. A change the drain discarded because its key was still uncut — the copy's own read of that chunk sees it — is not counted. |
| `changes_buffered` | Keys the buffer held at the end of the last cycle: changes waiting for an in-flight chunk to land, for a batch a constraint refused to be judged again while its chunk is in flight, or for the stream to pass a completion's read position. A batch the shadow still refuses once the copy has landed every key does not stay buffered: no chunk is left to resolve it, so the catch-up ends with the refusal. A figure that stays high after the copy has finished is therefore a catch-up waiting on the stream, not on a constraint. |
| `lag_bytes` | How far the confirmed position trails the server's write position, in WAL bytes, both as of the end of the last cycle; `0` until a cycle has run. The write position is `pg_current_wal_lsn()` read on the catch-up's own connection as the cycle ends, not the position the walsender reports in its keepalives: that is how far the walsender has decoded, which stays small exactly while a backlog is undecoded, so a lag taken from it would read near zero when the catch-up is furthest behind. Everything below the confirmed position is in the shadow or was discarded as uncut, so this is the WAL the catch-up still has to work through before the cutover can wait for it to reach zero. |

There is no completion figure for a catch-up, so its snapshots carry no `percent` or `eta_ns`:
it runs until its owner decides the shadow is close enough to the source to cut over, which
the owner judges from `lag_bytes` and `changes_buffered` together — a lag that shrinks to zero while changes stay buffered means
the stream is read but a chunk or a constraint is holding the flush back.

### Percent and ETA

`detail.percent` and `detail.eta_ns` are derived at each poll from the `work` that poll read
and the step's `step_elapsed_ns` on the tracker's clock; nothing behind them is stored. They
appear only on a running step whose operation has a measurable total and only while that total
is known; every other snapshot omits them — a terminal one included, since it carries no `work`.

| `operation` | `percent` measures | Omitted when |
| --- | --- | --- |
| `copy` | `rows_copied` / `rows_total` | `rows_total` is `0` (no catalog count) |
| `checksum` | `rows_hashed` / `rows_to_hash` | `rows_to_hash` is `0` (no catalog count) |
| `concurrent-index-build` | the server phase's band of the whole build, plus the share of the band its counter pair shows (below) | the server reports a phase the table does not know |
| `catch-up`, and every other operation | — | always |

Both row totals are the catalog's estimate, so a counter can reach or pass its total while work
remains. `percent` therefore never reaches `100` while the step runs — it stops at `99.99` — and
`eta_ns` is withdrawn once a counter has reached its total, because the total is then known to be
short and the work left is unknown. On a resumed copy `rows_copied` counts only this run's rows,
so the percent is this run's share of the source and ends short.

`eta_ns` is the step's elapsed time scaled by the share left over the share done — the step's
rate so far, projected — to the nearest whole second and never below one. It is omitted until
the step has run five seconds and done one percent of its work, below which the first chunks or
blocks dominate the rate.

A concurrent index build's percent comes from the phase PostgreSQL reports in
`pg_stat_progress_create_index.phase` and the counters the
[PostgreSQL documentation](https://www.postgresql.org/docs/current/progress-reporting.html#CREATE-INDEX-PROGRESS-REPORTING)
says that phase fills. Each phase owns a band of the whole build; the band widths are a
heuristic for wall time, with the two table scans and the index scan owning the wide bands.
A phase that counts nothing owns a zero-width band, because the server keeps a finished phase's
counters in place through the phase after it, and a wait on other sessions does not move with
`lockers_done`, since those sessions decide its length.

| Server phase | Fills from | Band |
| --- | --- | --- |
| `initializing`, `waiting for writers before build`, `building index: initializing` | — | 0 |
| `building index: scanning table` | `blocks_done` / `blocks_total` | 0–35 |
| `building index: sorting live tuples`, `building index: sorting dead tuples` | — | 35 |
| `building index: loading tuples in tree` | `tuples_done` / `tuples_total` | 35–50 |
| `building index`, or a `building index: …` sub-phase not listed here | blocks when `blocks_total` is published, tuples otherwise | 0–50 |
| `waiting for writers before validation` | — | 50 |
| `index validation: scanning index` | `blocks_done` / `blocks_total` | 50–65 |
| `index validation: sorting tuples` | — | 65 |
| `index validation: scanning table` | `blocks_done` / `blocks_total` | 65–95 |
| `waiting for old snapshots`, `waiting for readers before marking dead`, `waiting for readers before dropping` | — | 95 |

The `building index: …` sub-phases listed are the ones btree reports. A consumer that wants its
own rendering of a build still has `server_phase` and the counters verbatim.

## Phases

| Value | Meaning |
|---|---|
| `pending` | Execution has not started. |
| `running` | Execution is active. |
| `finished` | Terminal: completed successfully. |
| `failed` | Terminal: reached a terminal failure. |

A terminal snapshot is immutable: once `finished` or `failed` is observed, every later poll
returns the identical snapshot, elapsed values included.

## Operations

| Value | Meaning |
|---|---|
| `admitting` | A sequence's steps are still being validated; no statement has run yet. |
| `optimistic` | One bounded direct native attempt. |
| `brief` | A brief transactional sequence step. |
| `validate-constraint` | A constraint-validation scan. |
| `concurrent-index-build` | A concurrent index build (`work` is server-observed). |
| `copy` | The copy-and-swap row copy from the source table into its shadow (`work` is engine-measured). |
| `checksum` | The copy-and-swap checksum pass comparing the source table with its shadow and, under the `repair` policy, recopying differing chunks (`work` is engine-measured). |
| `catch-up` | The copy-and-swap catch-up applying the changes decoded from the source table's WAL to its shadow and confirming the applied position to the server (`work` is engine-measured). |

The transactional single-statement entry points report one step (`total_steps` `1`):
`ExecuteNativeWithProgress`, `ExecuteNativeAdoptingWithProgress`, and
`ExecuteIndexRenameWithProgress` under `optimistic`, and `ExecuteNativeValidatingWithProgress`
under `validate-constraint`, the operation a sequence's validation step reports.

## Polling semantics

The tracker is caller-owned and has no goroutines or timers. A poll during an active
concurrent index build performs one read of the server's progress view over the executor's
reserved session; a poll during a `copy`, `checksum` or `catch-up` step asks the engine's
work source once; every other poll is pure memory. On a query or source
error the returned snapshot still carries the last-known tracker state — `phase` is never
empty — with the error returned alongside for the caller to classify. Pollers serialize
against each other, so the reserved session and the work source each see one observation
at a time. A poller waits its turn for as long as its context lasts: one that gives up first,
or whose context has already ended when its turn comes, gets the last-known snapshot and
`progress.ErrProgressNotRead` wrapped with its context's error, having read nothing, so a
stalled poll never holds every other observer behind it. Test for `ErrProgressNotRead` before
testing for a context error: a context error without it came from the read itself.

The progress read itself never runs under the poller's context. It runs detached from it, under
its own deadline: a context that ends mid-read — an HTTP request timing out — closes the
connection the read rides on, and that connection is the reserved session the build's failure
verdict needs. A read that is in flight when its poller gives up therefore finishes on its own
terms and returns its result; the work source, which is not that session, is read under the
poller's context. Once the read is issued, `Progress` is not bounded by its context: it returns
when the server answers — within the pool's `statement_timeout` on a `pkg/dbconn` pool (30 s by
default) — and within twice `dbconn.DefaultStatementTimeout` (one minute) at the latest, when
the network has stopped answering. That margin holds for a pool with the default or a lower
`statement_timeout`; on a pool configured above it, or one whose sessions carry none, a read
that stalls that long closes the session. A caller that needs a hard return at its own deadline
calls `Progress` from its own goroutine. A deadline error without `ErrProgressNotRead` means the
reserved session stopped answering, not that the caller timed out — the case to surface, since
the build's verdict runs on that session.

The handoffs that end a poll target's ownership of the step — stopping a build or a work
source, or replacing one with the other — wait for an observation in flight before they
return, so the engine never releases a session or the state a source reads while a poll is
still using it. That makes the work source part of the engine's stop path: its `Work` must
bound itself (memory reads, or catalog reads on a session with `statement_timeout` set) and
honour the poll's context, because a poll that returns only when its observer gives up
would stall the engine behind an observer that never does. A `Work` that reads the catalog
is a CO-9 read site — `pg_catalog`-qualified, tested under a shadowing `search_path`.

### Cancelling a concurrent index build

The tracker is also the operator's stop path for a running concurrent index build:
`Tracker.CancelBuild` signals the build's backend over the same reserved session, and only
while the build is active — the tracker never hands out the backend PID, so a caller cannot
hold one past the build's return and cancel whatever the pool next runs on that backend. The
signal itself runs under its own short deadline, detached from the caller's context: a caller
deadline expiring mid-signal must not tear down the session the build's failure verdict needs.
`CancelBuild` waits for an in-flight poll or another cancel to release the reserved session,
and that wait is bounded by the caller's context: a caller that gives up — while waiting, or
in the instant the session comes free — sends nothing and gets `ErrCancelNotDispatched`
wrapped with its context error, so it can tell "never sent" apart from a context error that
came back after the signal was sent.

The one question a consumer wiring a cancel verb has to answer is "may this cancel have
reached the build?", and the answer falls into four classes:

| `CancelBuild` result | Signal reached the server? | Safe to retry the cancel? |
| --- | --- | --- |
| `nil` | sent, to a backend the same statement read as active | not needed; wait for the build's own return |
| `ErrCancelNotDispatched` (wrapped with the caller's context error) | no | yes |
| `ErrNoActiveBuild`, `ErrBuildNotRunning`, `ErrBuildUnobservable` | no signal delivered | per each sentinel's own doc: nothing to signal, retry later, or signal by another route |
| any other error — a session failure, or a context error *without* `ErrCancelNotDispatched` | unknown; the signal query had been issued | treat as possibly sent: a later `cancelled-externally` may be this cancel |

Check order is part of the contract. The second row matches both the sentinel and the context
error, so a consumer that already classifies `context.DeadlineExceeded` as "possibly sent"
must test for the sentinel first, or it records a cancel that was never sent as possibly
delivered:

```go
switch {
case errors.Is(err, progress.ErrCancelNotDispatched):
	// nothing was sent: retry, or report the cancel as not delivered
case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
	// the signal query was issued: treat the cancel as possibly delivered
}
```

A nil return means the cancel request was *sent* to a backend the server, in the same
statement, had just reported active — not that the build has stopped, and not a guarantee
the build was still running when the signal arrived. The build's own return, with
`cancelled-externally`, is the confirmation. The reserved session's role must be able to
signal the build's backend (the same role, or a member of `pg_signal_backend`); otherwise
`pg_cancel_backend` raises an error, which `CancelBuild` returns wrapped — a permanent
condition of the role, not one a retry clears. `CancelBuild` refuses to signal blind:
`ErrBuildNotRunning` when the server shows no statement running on the backend (the build has
not reached the server yet, or has already finished), and `ErrBuildUnobservable` when the
server cannot say — the backend is hidden from this role, or activity tracking is off — so an
operator is never told to wait for a build that is in fact running. A build the caller's own
context ended reports `cancelled-by-caller`.

## Example

A poll during step 2 of a 3-step sequence, mid concurrent index build — an access method that
reports no sub-phase, 11 of 40 blocks into the 0–50 build band, so 13.75%; the step has run
under five seconds, so no ETA yet (`TestSnapshotJSONShape` pins it):

```json
{
  "format_version": 9,
  "phase": "running",
  "step": 2,
  "total_steps": 3,
  "elapsed_ns": 2750000000,
  "step_elapsed_ns": 750000000,
  "detail": {
    "operation": "concurrent-index-build",
    "statement": "CREATE INDEX CONCURRENTLY idx ON public.t (id)",
    "server_phase": "building index",
    "active": true,
    "attempt": 2,
    "current_locker_pid": 31337,
    "percent": 13.75,
    "work": {
      "rows_copied": 0,
      "rows_total": 0,
      "bytes_copied": 0,
      "bytes_total": 0,
      "chunks_compared": 0,
      "rows_hashed": 0,
      "rows_to_hash": 0,
      "chunks_mismatched": 0,
      "chunks_repaired": 0,
      "chunks_reread": 0,
      "settle_rows_read": 0,
      "changes_applied": 0,
      "changes_buffered": 0,
      "lag_bytes": 0,
      "blocks_done": 11,
      "blocks_total": 40,
      "tuples_done": 7,
      "tuples_total": 21,
      "lockers_total": 3,
      "lockers_done": 1
    }
  }
}
```

A poll during step 2 of a 4-step copy-and-swap, mid row copy — 1200 of an estimated 5000 rows
in six seconds is 24%, projecting nineteen seconds more (`TestSnapshotJSONShapeForACopyStep`
pins it):

```json
{
  "format_version": 9,
  "phase": "running",
  "step": 2,
  "total_steps": 4,
  "elapsed_ns": 8000000000,
  "step_elapsed_ns": 6000000000,
  "detail": {
    "operation": "copy",
    "statement": "INSERT INTO public.t_shadow (id) SELECT id FROM public.t WHERE id BETWEEN $1::bigint AND $2::bigint ON CONFLICT (id) DO NOTHING",
    "active": true,
    "percent": 24,
    "eta_ns": 19000000000,
    "work": {
      "rows_copied": 1200,
      "rows_total": 5000,
      "bytes_copied": 98304,
      "bytes_total": 409600,
      "chunks_compared": 0,
      "rows_hashed": 0,
      "rows_to_hash": 0,
      "chunks_mismatched": 0,
      "chunks_repaired": 0,
      "chunks_reread": 0,
      "settle_rows_read": 0,
      "changes_applied": 0,
      "changes_buffered": 0,
      "lag_bytes": 0,
      "blocks_done": 0,
      "blocks_total": 0,
      "tuples_done": 0,
      "tuples_total": 0,
      "lockers_total": 0,
      "lockers_done": 0
    }
  }
}
```

A poll during step 3 of a 4-step copy-and-swap, mid checksum pass under the `repair` policy —
four chunks compared covering 3500 of an estimated 5000 rows (70%), two found differing and
recopied, one of the two reread so far; under five seconds into the step, so no ETA yet
(`TestSnapshotJSONShapeForAChecksumStep` pins it):

```json
{
  "format_version": 9,
  "phase": "running",
  "step": 3,
  "total_steps": 4,
  "elapsed_ns": 2750000000,
  "step_elapsed_ns": 750000000,
  "detail": {
    "operation": "checksum",
    "active": true,
    "percent": 70,
    "work": {
      "rows_copied": 0,
      "rows_total": 0,
      "bytes_copied": 0,
      "bytes_total": 0,
      "chunks_compared": 4,
      "rows_hashed": 3500,
      "rows_to_hash": 5000,
      "chunks_mismatched": 2,
      "chunks_repaired": 2,
      "chunks_reread": 1,
      "settle_rows_read": 0,
      "changes_applied": 0,
      "changes_buffered": 0,
      "lag_bytes": 0,
      "blocks_done": 0,
      "blocks_total": 0,
      "tuples_done": 0,
      "tuples_total": 0,
      "lockers_total": 0,
      "lockers_done": 0
    }
  }
}
```

A poll during step 3 of a 4-step copy-and-swap, mid catch-up — many changes applied, a few
buffered behind an in-flight chunk, some WAL still to confirm
(`TestSnapshotJSONShapeForACatchUpStep` pins it):

```json
{
  "format_version": 9,
  "phase": "running",
  "step": 3,
  "total_steps": 4,
  "elapsed_ns": 2750000000,
  "step_elapsed_ns": 750000000,
  "detail": {
    "operation": "catch-up",
    "active": true,
    "work": {
      "rows_copied": 0,
      "rows_total": 0,
      "bytes_copied": 0,
      "bytes_total": 0,
      "chunks_compared": 0,
      "rows_hashed": 0,
      "rows_to_hash": 0,
      "chunks_mismatched": 0,
      "chunks_repaired": 0,
      "chunks_reread": 0,
      "settle_rows_read": 0,
      "changes_applied": 8200,
      "changes_buffered": 37,
      "lag_bytes": 65536,
      "blocks_done": 0,
      "blocks_total": 0,
      "tuples_done": 0,
      "tuples_total": 0,
      "lockers_total": 0,
      "lockers_done": 0
    }
  }
}
```
