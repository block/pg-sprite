# Running a copy-and-swap

Some schema changes cannot run in place without blocking the table, most commonly a column
type change such as `integer` to `numeric(12,2)`. pg-sprite routes these to **copy-and-swap**:
it builds the new shape as a shadow table, copies the rows into it in chunks, verifies the
copy, and swaps it in under the table's name with a short, bounded lock.

This page is the operator's guide: how to open the route, the two ways to run it, how to
choose, what each needs, and how to stop, resume, and start over. The design is in
[copy-and-swap-design.md](copy-and-swap-design.md); every refusal is in
[limitations.md](limitations.md) and [refusal-classes.md](refusal-classes.md).

## Contents

- [Preview: the route is closed until you open it](#preview-the-route-is-closed-until-you-open-it)
- [Live or offline](#live-or-offline)
- [What each run needs](#what-each-run-needs)
- [Free disk space](#free-disk-space)
- [Slot lag ceiling](#slot-lag-ceiling)
- [Lock budget](#lock-budget)
- [Run it](#run-it)
- [Partitioned tables](#partitioned-tables)
- [Stop, resume, and start over](#stop-resume-and-start-over)

## Preview: the route is closed until you open it

Copy-and-swap is in preview: it has not yet been exercised under production-like load, so it
runs only when you open it for the run with `--copy-and-swap` (`CopySwapOptions.Enabled` as a
library caller). Without the flag, a statement the planner routes to copy-and-swap is refused
before the route's preflight runs or anything is written — target resolution and planning
still read the catalog to route it — and every native change is unaffected:

```console
$ pg-sprite migrate --free-disk 1GiB --json \
    --alter 'ALTER TABLE public.order_archive ALTER COLUMN amount TYPE numeric(12,2)'
{
  "outcome": "refused",
  "reason": "copy-and-swap-refused",
  "class": "capability-boundary",
  "cause": "copy-and-swap-not-enabled",
  "statement": "ALTER TABLE public.order_archive ALTER COLUMN amount TYPE numeric(12,2)",
  "table": "public.order_archive",
  "detail": "copy-and-swap is in preview and not enabled for this run: the change needs a shadow-table copy and cutover, which runs only when the policy opts in (migrate --copy-and-swap on the CLI, with --free-disk SIZE naming the free space on the table's volume, which the route's preflight checks; Options.CopySwap.Enabled in the library); nothing was executed"
}
```

The other route flags — `--free-disk`, `--slot-lag-ceiling`, `--cutover-attempts`,
`--max-partitions`, `--block-writes`, `--keep-old`, `--restart` — open nothing on their own; they govern a run that `--copy-and-swap` has opened.
`--dry-run` takes the flag as the run does: without it, the dry run ends in this same refusal
verdict and exit 2, so a check on the dry run never passes a change its run refuses. With it,
`migrate --alter --dry-run` takes the other route flags as the run does too and runs the
route's preflight under them, writing nothing: a live run on a server without logical
decoding, a shadow that would not fit `--free-disk`, a table shape the route does not carry,
or a role without the route's privileges ends the dry run in the run's own refusal verdict,
exit 2, and otherwise it prints the plan the run executes, whose `apply:` line is the same
command without `--dry-run`. So the run's command line with `--dry-run` added previews that
run, including the two refusals the run makes from the table's checkpoint row: `restart-swap-committed`, when `--restart` names a run whose swap already committed (rerun without `--restart` to finish it), and `resume-row-terminal`, when a finished `--keep-old` run's retained source still stands (end the rollback window first); the dry run reads that row and the catalog without the table's lock, and the run reads them again under it. The other refusals a `--restart` makes from the row, a slot the row names that is not the table's own and a cutover row whose swap the catalog cannot call, are left to the run, so a clean dry run does not promise that a restart over such a row starts. A pipeline keeps one command line for both. `migrate --desired --dry-run` takes
`--free-disk`, `--slot-lag-ceiling`, `--cutover-attempts`, and `--keep-old` as the run does and makes the run's
admission check: the route's preflight, once, against the live table, and then the `resume-row-terminal`
reading of the table's checkpoint row, before any planned statement runs, writing nothing, ending in
the run's own whole-plan refusal when it refuses; the run makes the same check, so it refuses the plan
before a native statement ahead of the copy-and-swap one commits. A
copy-and-swap statement planned after another statement is checked again when the run reaches
it, against the table that statement leaves, and the dry run's plan says so. With
`--desired`, a derived plan that routes any statement to copy-and-swap is refused whole,
native statements included, unless the flag is set. `--force` keeps its meaning: it runs the
statement natively, bypassing the route and this gate alike.

Every example on this page that runs a copy-and-swap carries the flag.

## Live or offline

| | Live (default) | Offline (`--block-writes SCHEMA.TABLE`) |
| --- | --- | --- |
| Application writes during the run | Keep working. pg-sprite reads them from the WAL through a logical replication slot and replays them onto the shadow. | Refused. pg-sprite fences the table with a trigger, and every write fails with SQLSTATE `55006` until the swap commits. If the run stops or is killed first, writes keep failing until you finish or discard it ([below](#stop-resume-and-start-over)). |
| Server requirements | `wal_level = logical`, a free replication slot (none for a resume whose own slot still stands, even a lost one), and two free WAL senders (a resume that only finishes a committed swap needs no free slot, and one free WAL sender while its slot stands, to drop it) | None beyond the copy itself |
| Holds on the server while it runs | A replication slot, which keeps WAL until pg-sprite consumes it | A trigger on the table |
| Run time | Copy, then catch up with the writes made meanwhile, verify, swap | Copy, verify, swap |

**Choose live** for a table the application writes to in normal operation, on a server with
logical decoding enabled.

**Choose offline** when writes to the table are already stopped or can be stopped for the run:

- archive, history, or reference tables nothing writes to;
- a maintenance window, or a feature flag that pauses the table's writer;
- a server without logical decoding. On Aurora and RDS that needs
  `rds.logical_replication = 1`, a parameter that takes a reboot.

`--block-writes` is your declaration that nothing needs to write the table. Its value must name
the table the statement changes, exactly as `SCHEMA.TABLE`; a value naming any other table
stops the run before anything executes, so a flag left in a script cannot take the next
table offline. It applies to `migrate --alter` only: `migrate --desired` rejects it, because
there the derived plan, not you, decides how many statements take a copy and so how long
writes fail. Run each statement with `migrate --alter --block-writes` instead. pg-sprite does
not take the declaration on trust: the fence refuses any write that does arrive, so nothing is
lost, but the application sees errors for the whole run.
The fence and why it also covers replication apply workers are described in
[engine-role.md](engine-role.md#the-write-fence).

## What each run needs

Both:

- a table shape copy-and-swap carries: a usable primary key (one `smallint`, `integer`, or
  `bigint` column; [primary-keys.md](primary-keys.md) covers adding one to a table without
  it), and none of the shapes the
  [copy-and-swap row in limitations.md](limitations.md) lists, such as foreign keys,
  triggers, dependent views, or partitioning. The preflight refuses anything else with a
  typed `copy-and-swap-refused` cause before it builds anything;
- the privileges in [engine-role.md](engine-role.md) for tier 3, including those the swap needs
  on the table's extended-statistics objects and `USAGE` and `CREATE` on the table's schema
  for the table's owner itself: the shadow is built as the owner, so a grant to the engine
  role alone is refused as `insufficient-privileges` with the owner's `GRANT`. A resume that
  only finishes a swap that already committed, and a `discard` that drops a shadow, create
  nothing and ask the owner for `USAGE` alone. Every such resume is asked, including one
  under `--keep-old` and one whose retained source is already gone: the check runs before
  the run's options are known and asks every finish alike;
- `--free-disk`, described next.

A table with several shapes copy-and-swap doesn't carry is refused once, with all of them.
`cause` and `class` are the first, and `causes` lists every one with the objects behind it
and what to do next:

```console
$ pg-sprite migrate --copy-and-swap --block-writes public.rls188 --free-disk 1GiB --json \
    --alter 'ALTER TABLE public.rls188 ALTER COLUMN amount TYPE bigint'
{
  "outcome": "refused",
  "reason": "copy-and-swap-refused",
  "class": "capability-boundary",
  "cause": "copy-and-swap-force-rls",
  "statement": "ALTER TABLE public.rls188 ALTER COLUMN amount TYPE bigint",
  "table": "public.rls188",
  "detail": "copy-and-swap refuses the table shape for 3 reasons: (1) copy-and-swap-force-rls: … (2) copy-and-swap-triggers: … (3) copy-and-swap-publication-member: …",
  "causes": [
    {
      "cause": "copy-and-swap-force-rls",
      "class": "capability-boundary",
      "detail": "the table has FORCE ROW LEVEL SECURITY; the owner-run copier would be subject to its policies",
      "next_step": "copy-and-swap doesn't copy a table with FORCE ROW LEVEL SECURITY yet; make this change another way, and keep FORCE ROW LEVEL SECURITY on, since without it the table's owner bypasses its policies"
    },
    {
      "cause": "copy-and-swap-triggers",
      "class": "capability-boundary",
      "detail": "the table has 1 user trigger (rls188_set_updated_at)",
      "next_step": "copy-and-swap doesn't carry triggers yet, and trigger rls188_set_updated_at is on this table; make this change another way rather than drop it for the run, which would stop what it does while the copy runs"
    },
    {
      "cause": "copy-and-swap-publication-member",
      "class": "capability-boundary",
      "detail": "1 publication other than the engine's own publishes the table: pub188",
      "next_step": "copy-and-swap doesn't re-point publications yet, and publication pub188 publishes this table; make this change another way rather than take the table out of it, which would stop its subscribers receiving its changes"
    }
  ]
}
```

No next step asks you to drop a trigger, foreign key, publication, policy, or view for the
run: the application would lose what it does while the copy runs. The shapes you can change
safely are a missing primary key, which you add online as [primary-keys.md](primary-keys.md)
shows, and a replica identity of `NOTHING`, which `ALTER TABLE ... REPLICA IDENTITY DEFAULT`
fixes.

The environment checks below run only once the table's shape passes, because they take the
shape's proof as input. So that a table refused for its shape does not learn on the next run
that the server needs a restart, a live run refused for its shape also previews the
environment checks that need no proof: logical decoding (`wal_level`), a replication slot
another database or a physical slot holds under the name the run would use, and free
replication slots and WAL senders. Each problem the preview finds is listed after the
shape causes, under its usual environment cause, with `"advisory": true`:

```json
    {
      "cause": "copy-and-swap-logical-decoding-unavailable",
      "class": "environmental",
      "detail": "wal_level is replica; set wal_level = logical (a restart-only setting)",
      "next_step": "set wal_level = logical, which takes effect only after a server restart, or run the change with the table's writes blocked, which decodes no WAL; this is a preview: the full environment check runs once the table's shape passes",
      "advisory": true
    }
```

The preview reads server settings and the replication views only, so it takes no lock on the
table. It leaves out the disk check, which reads the table's size (a read that locks the
table) and what a stopped run already holds (a read that locks the shadow). An offline run
(`--block-writes`) needs none of the previewed facts, so it gets no preview. `migrate
--desired` takes no `--block-writes` and always runs live, so a plan it refuses for the
table's shape, in its `--dry-run` too, lists the same advisory causes; their next step names
`migrate --alter --block-writes SCHEMA.TABLE`, one planned statement at a time, as the way to
run offline instead. The preview
decides nothing: once the shape passes, the full environment check runs as below and may
still refuse, for disk headroom or a setting that changed in between.

Live runs also need logical decoding. Without it, a live run is refused before anything is built:

```console
$ pg-sprite migrate --copy-and-swap --free-disk 1GiB --json \
    --alter 'ALTER TABLE public.order_archive ALTER COLUMN amount TYPE numeric(12,2)'
{
  "outcome": "refused",
  "reason": "copy-and-swap-refused",
  "class": "environmental",
  "cause": "copy-and-swap-logical-decoding-unavailable",
  "statement": "ALTER TABLE public.order_archive ALTER COLUMN amount TYPE numeric(12,2)",
  "table": "public.order_archive",
  "detail": "copy-and-swap refuses the environment (copy-and-swap-logical-decoding-unavailable): wal_level is replica; set wal_level = logical (a restart-only setting)"
}
```

Either enable logical decoding, or run with `--block-writes SCHEMA.TABLE` if the table can go
without writes for the run.

## Free disk space

The shadow table is a full second copy of the table and its indexes, so the preflight requires
free space of at least twice the table's heap, indexes, and TOAST. A live run also needs room
for the WAL its replication slot may retain, so its preflight adds the
[slot lag ceiling](#slot-lag-ceiling) to that figure: 1 GiB unless you pass
`--slot-lag-ceiling`. A live run on a 10 GiB table therefore needs 21 GiB free by default; an
offline run (`--block-writes`) holds no slot and needs 20 GiB. PostgreSQL cannot report the
free space on its own volume over SQL, so you pass it with `--free-disk` (binary units: `MiB`,
`GiB`, `TiB`). A run without it, or with less than it needs, is refused with cause
`copy-and-swap-disk-headroom`; for a live run the detail names both the shadow's figure and
the ceiling's.

- **Self-managed PostgreSQL:** run `df -h` on the volume holding the data directory.
- **Amazon RDS for PostgreSQL:** read the instance's `FreeStorageSpace` metric in CloudWatch.
- **Aurora PostgreSQL:** the cluster volume grows on demand, but only up to a maximum. Read the
  cluster's `AuroraVolumeBytesLeftTotal` metric in CloudWatch, the space left before that
  maximum, and pass the lower of it and any storage quota you set.

Never pass a made-up large value: the check is the only thing between the copy and a full
volume. We would like to remove this flag by reading the free space where the platform exposes
it. Until then it stays required.

A resumed run is asked only for what is left to grow. The space the stopped run already holds
is gone from the free space you measure, so the resume's preflight subtracts it from the
requirement: the shadow's size so far, and, for a live run, the WAL its replication slot
retains. pg-sprite reads both from the server, not from the saved progress. Say a live run on
a 10 GiB table stopped with 6 GiB of shadow built and 1.5 GiB of WAL in its slot, and you
resume it with `--slot-lag-ceiling 2GiB`. The resume needs 20 − 6 = 14 GiB for the shadow and
2 − 1.5 = 0.5 GiB for the slot, 14.5 GiB in all. Pass the free space the volume has now, as for
any run. Neither discount goes past its own requirement, and anything pg-sprite cannot read
(no shadow, a slot that is gone or lost, a server that cannot measure the WAL) counts as
nothing held, so the check falls back to a fresh run's figure. A run that stopped after its
swap committed, before it finished, is asked for no space at all when its statement runs
through copy-and-swap again: that run only drops the slot, drops the retained old table (or,
with `KeepOld`, leaves it and takes its write fence off), and records the change done, so it
grows nothing on the volume. The admission is for that run alone: if the row has moved by the
time the run holds the table's lock — another run finished it, or it was deleted or replaced —
the run refuses with `finish-admission-stale` and writes nothing, and the next run is checked
again. A stopped row whose retained old table was renamed away or changed owner is measured as
a run that still copies, so a tight volume reports disk headroom first; with room, the run
then refuses with `cutover-relation-replaced`. A run with
`--restart SCHEMA.TABLE` is checked as a fresh run: it discards what the stopped run held
before it builds anew.

## Slot lag ceiling

A live run's replication slot keeps WAL on the server until pg-sprite has applied the changes
in it. The run stops when the slot holds more than the slot lag ceiling: 1 GiB unless you pass
`--slot-lag-ceiling SIZE` (`CopySwapOptions.SlotLagCeilingBytes` as a library caller). An
offline run holds no slot, so the flag is refused with `--block-writes`. The ceiling, the
1 GiB default included, counts against `--free-disk` beside the shadow (see
[Free disk space](#free-disk-space)), so a ceiling the volume cannot hold is refused with cause
`copy-and-swap-disk-headroom` before anything is built. That check is a floor on the free
space, not a guarantee the slot cannot fill the volume: the check counts the ceiling once, and as
the next paragraph says, the slot can stand over it. A busy slot sized as below peaks at about
twice its ceiling just before PostgreSQL frees WAL, and the run stops once a cycle reads more
than three times the ceiling (`decode.RetainedHardLimit` gives that figure in bytes), so leave
the volume room for about three times the ceiling plus a catch-up cycle of the cluster's WAL.

The ceiling is a stop threshold pg-sprite checks once per catch-up cycle, not a limit
PostgreSQL enforces on the slot. The slot can hold more than the ceiling by the time a cycle
reads it, and retained WAL is allowed over it for a short grace (see `wal-retained` below).
Stopping frees no WAL: the slot stays so the next run can resume, and it keeps retaining WAL
for as long as the source takes writes. After a stop, watch the slot's retained WAL
(`pg_replication_slots`) and either resume soon or drop the slot deliberately, and raise the
ceiling only with free space on the volume for that much WAL, read the way
[Free disk space](#free-disk-space) describes for your platform.
[replication-slots.md](replication-slots.md) explains what the slot holds on the server and is
the runbook for checking it, resuming, dropping it, and starting over.

`SIZE` is a positive whole number of bytes, optionally followed by a binary unit: `B`, `KiB`,
`MiB`, `GiB`, or `TiB`, case-insensitive; `KB`, `MB`, `GB`, and `TB` mean the same binary
multiples. `2GiB` and `2147483648` are the same ceiling. Zero, negative values, fractions such
as `1.5GiB`, and other units are refused as a usage error (exit 1) before anything runs. There
is no lower limit beyond one byte, as in the library, but a live run needs more than about 15
seconds and a catch-up cycle of the cluster's WAL, with margin, or it stops `wal-retained` even
while pg-sprite keeps up (see below); a ceiling well below the default stops a busy run sooner,
not more safely.

The run stops with a failed verdict (exit 1) whose detail says which of three causes ended it
and spells a ceiling to rerun with: twice the WAL the slot retained, never below twice the
ceiling, rounded up to a power of two;
with `--json` the verdict's `code` is `slot-lag-exceeded`, its `cause` is that cause's token,
and its `slot_lag` object carries the slot's figures and that suggested ceiling,
and the library's `decode.SlotLagExceededError` carries the same as its `Cause`. The
slot and the saved progress stay for the next run to resume from, though a resume under the
same ceiling can stop again, depending on the cause:

- **`stream-behind`:** more WAL than the ceiling was waiting for pg-sprite to confirm, so
  pg-sprite fell behind the source's writes. The slot keeps that unconfirmed WAL after the
  stop, so running the same command again under the same ceiling is refused
  (`resume-slot-backlog`) before it opens the stream or restarts the copy: no shadow row is
  cleared or copied and the slot confirms nothing. The check reads the slot as it stands at
  the resume, so a resume admitted just under the ceiling can still stop `stream-behind`.
- **`wal-retained`:** pg-sprite kept up, but the server retained more WAL than the ceiling
  for longer than it takes to release WAL pg-sprite has confirmed: an open or prepared
  transaction holds it back, or the cluster writes more WAL per release interval and cycle than
  the ceiling holds. PostgreSQL frees a slot's WAL in steps about 15 seconds apart, and on a
  busy source each step stops one step short, so the slot keeps between 15 and 30 seconds of the
  cluster's WAL even while pg-sprite keeps up. That is everything the server logs, not only the
  application's writes: the copy's own inserts into the shadow and other databases count too.
  The ceiling must hold more than 15 seconds and a catch-up cycle of it, with margin (ten
  percent covers a record the server logs late or a stream a cycle slower);
  `make slot-release-proof` logs the three measures on a busy test source.
- **`wal-retained-hard-limit`:** pg-sprite kept up, but a cycle read the slot retaining more
  than three times the ceiling before that grace had passed. A healthy slot peaks at about
  twice its ceiling, so this is either a transaction holding the WAL back or a write rate the
  ceiling cannot hold.

What to do for each cause, including how to find a transaction holding the WAL and how to
resume with a higher ceiling, is the runbook's
[The run stopped at the ceiling](replication-slots.md#the-run-stopped-at-the-ceiling).

## Lock budget

`--lock-timeout` (`CopySwapOptions.LockTimeout`; 3s unless set) is the `lock_timeout` of every
step of the run that locks the table, its shadow, or the retained source, the same lock budget
the native steps run under, so one flag says how long the application may wait behind any lock
request pg-sprite makes. With `--copy-and-swap` it must be shorter than 15s, whatever the
statement routes to: the swap waits for the table's lock and the shadow's in one statement
under the steps' 30s statement timeout, and two waits that overrun it end the run with no
retry. Every step below runs under it:

| Step | Lock on the user's table | What can block it |
|---|---|---|
| Shadow build (`LIKE`) | `ACCESS SHARE` on the source | DDL on the table |
| Write fence install (`--block-writes`) | `SHARE ROW EXCLUSIVE` on the source | an open write transaction, DDL |
| Write fence removal (`--block-writes` with `--keep-old`; every `--restart`, live runs included; the unwind after a failed first save) | `ACCESS EXCLUSIVE` on the source or the `_old` table, requested even when no fence stands | any reader or writer, and the readers and writers that queue behind the request |
| Each copy chunk, verification chunk, and flush of captured changes | `ACCESS SHARE` on the source and the shadow | DDL on the table |
| Cutover gate, the shadow's and the swapped table's inspection on a resume | none of its own: catalog reads | — |
| Statistics refresh of the shadow (`ANALYZE`, before the swap; see [Run it](#run-it)) | `SHARE UPDATE EXCLUSIVE` on the shadow only | another `ANALYZE`, a `VACUUM`, or DDL on the shadow |
| Each cutover attempt | `ACCESS EXCLUSIVE` on the source and the shadow | any reader or writer (see below) |
| Drop of the retained source (without `--keep-old`) | `ACCESS EXCLUSIVE` on the `_old` table | any reader or writer of the old table |

A step outside the cutover that waits out the lock timeout stops the run with a failed verdict
(exit 1) carrying the server's lock-timeout error (SQLSTATE `55P03`); the saved progress stays,
so running the same command again resumes the run from the step it stopped at. The checkpoint
table, the run's advisory table lock, and the replication slot are the engine's own, and the
publication's `CREATE PUBLICATION` takes a lock that conflicts with no reader or writer, so
those keep their own bounds. A library host that sets `CopySwapOptions.Copier.LockTimeout`
keeps that value for the copy chunks.

`pg-sprite discard` runs under the same budget: its shadow drop and its write fence removal
each take `ACCESS EXCLUSIVE` (on the shadow, and on the source of a `--block-writes` run)
under `--lock-timeout` (`RunOptions.Shadow.LockTimeout` for a library caller of
`Runner.Discard` and `Runner.DiscardGone`; 3s unless set), which must be shorter than their
30s statement timeout. Like each cutover attempt, the fence removal first waits outside the
lock queue, for up to the same budget, while a reader or writer holds the source, so the
table's queries do not queue behind a request waiting on it; a holder that outlasts the wait
stops the discard before the lock is requested, with `executor.LingeringHolderError` naming it
(`budget-lock-exceeded`), beside the shadow already dropped. A `--restart` of the same run
takes the fence off without this wait, as the table above says. The shadow drop locks the shadow
alone, which no application reads, so it requests its lock at once, and a session holding the
shadow past the budget stops the discard with SQLSTATE `55P03` before anything is dropped. A
drop whose request waits out the budget carries an `executor.BudgetError` on the lock beside
that server error, so it is `budget-lock-exceeded` too, and the discard report's `cause` names
that code for every one of these stops.
Either way a second discard finishes the job
([Abandon a stopped copy-and-swap run](cli.md#abandon-a-stopped-copy-and-swap-run)).

### Cutover

The swap takes an `ACCESS EXCLUSIVE` lock on the table and its shadow, brief at the defaults:
it is held through the final drain and the renames, each statement bounded by its own timeout,
so a raised `--lock-timeout` lengthens the longest hold too. pg-sprite never
queues that lock behind a reader or writer: each attempt first waits, outside the lock queue,
for every transaction that holds the table to finish, then requests the lock under
`lock_timeout`, so the application waits behind the request for at most that long. An attempt
that finds the table still held, or whose lock request times out, gives way and tries again
after a backoff of half a second, then one second, and so on. A live run first waits outside
the queue for the whole budget, its stream still applied, before it ends its stream and swaps.

Two flags set the cutover's budget:

- `--cutover-attempts N` (`CopySwapOptions.CutoverLockAttempts`): how many attempts the
  swap makes, from 1 to 10; 5 unless set.
- `--lock-timeout` (`CopySwapOptions.LockTimeout`): how long each attempt waits outside
  the queue and then in it.

A reader or writer that holds the table through the cutover stops the run after about the
attempts times the lock timeout, plus the backoffs between them: 5 × 3s + 5s = 20s with the
defaults, 2 × 1s + 0.5s = 2.5s with `--cutover-attempts 2 --lock-timeout 1s`. The run stops
with a failed verdict (exit 1) whose `code` is `budget-lock-exceeded`, whose detail names
the backend that held the table, and whose `attempts` is how many of the attempts ran; nothing was swapped, and the shadow, the saved progress, and
the run's slot or fence stay, so running the same command again once that transaction has
ended resumes the run and finishes the swap. Lower the budget to give way sooner on a hot table
whose readers cannot tolerate even a short stall; raise it to wait longer on a busy one whose
long reports keep outlasting the default. Raising it has a cost at both ends. At the largest
values allowed, 10 attempts of just under 15s, a reader that never lets go holds the run for
about 172s before it stops; a `--block-writes` run keeps the table's writes blocked for all of
that and after the stop, until the same command runs again; and on a live run each lock
request that does queue stalls the application behind it for up to `--lock-timeout`. The
budget is a property of each run, not of the saved progress: a resume may pass a different one.

After the swap, the table's name points at the new table. An application session's prepared
statements follow the name to it, and one whose result includes the retyped column, or
`SELECT *` on the table, fails with `cached plan must not change result type` until the
session prepares it again, as after an in-place retype
([what the application sees](cli.md#what-the-application-sees-after-a-column-change)).

## Run it

```sh
export PGSPRITE_URL='postgres://app_owner:…@db-primary.example.com:5432/shop?sslmode=verify-full'

# Preview: the live run's command line with --dry-run added; runs the route's
# preflight under its flags and prints the plan, or the run's refusal, and writes nothing
pg-sprite migrate --copy-and-swap --free-disk 50GiB --dry-run \
  --alter 'ALTER TABLE public.orders ALTER COLUMN amount TYPE numeric(12,2)'

# Live: the application keeps writing
pg-sprite migrate --copy-and-swap --free-disk 50GiB \
  --alter 'ALTER TABLE public.orders ALTER COLUMN amount TYPE numeric(12,2)'

# Offline: the table's writes are blocked for the length of the run
pg-sprite migrate --copy-and-swap --free-disk 50GiB --block-writes public.order_archive \
  --alter 'ALTER TABLE public.order_archive ALTER COLUMN amount TYPE numeric(12,2)'
```

Point `PGSPRITE_URL` directly at the primary, not at a connection pooler.

A successful run prints one verdict, `executed-via-copy-and-swap`, and exits 0. The live
run above, with `--json`:

```json
{
  "outcome": "executed-via-copy-and-swap",
  "statement": "ALTER TABLE public.orders ALTER COLUMN amount TYPE numeric(12,2)",
  "table": "public.orders",
  "detail": "verified 52693 rows in 26 chunks (1 settled against the stream); the retained source is dropped; the new table was analyzed before the swap, so the planner has its statistics",
  "swap_lsn": "0/3F2A1B8",
  "verification": {
    "rows": 52693,
    "chunks": 26,
    "settled": 1,
    "unsettled": 2,
    "carried": 3
  },
  "statistics_refresh": {
    "columns": [
      "amount"
    ],
    "refreshed": true
  }
}
```

The `--block-writes` run's verdict also carries `"writes_blocked": true`, and its `detail`
ends by saying writes to the table were blocked for the length of the run.

`swap_lsn` is the server's WAL position read inside the swap transaction, under its lock:
writes to the table after it exist only in the new table. `verification` is what the
verification pass compared: rows hashed, chunks compared, and, for a live run, the chunks it
settled against the stream, the chunks it could not settle, and how many keys of those it left
for the swap to compare under its lock (`carried`, a count, never the keys). `detail` states
the rows, chunks, and settled chunks too; `unsettled` and `carried` are only in the object.
On this outcome a non-zero `unsettled` or `carried` is a record, not a warning: the swap compared those keys under its lock and would have refused had any differed.

The table the swap moves in is a new relation, and a new relation has no planner statistics:
no row count and nothing in `pg_stats`. Left that way, the planner estimates every query on
the table from defaults until autovacuum next analyzes it, which on a busy server can be
minutes, and on a table with `autovacuum_enabled = false` (a storage parameter the swap keeps)
is never. So once the verification pass and the cutover gate have passed, pg-sprite runs a
whole-table `ANALYZE` on the shadow, before the swap. `ANALYZE` only reads a sample of the
shadow and blocks neither the copy's writes, a live run's catch-up, nor anything on the
source. In a `--block-writes` run the source's writes are fenced until the swap, so the
fence lasts as long as the `ANALYZE` too: up to the lock and statement budgets (3 s and
30 s) longer. The per-column and extended statistics targets the shadow carries over from the
source are already set, so it samples as the source would be sampled. The statistics belong
to the shadow's relation, which the swap renames to the source's name, so the planner has the
row count, per-column statistics, and extended statistics data the moment the swap commits.
`statistics_refresh` reports it in the same shape the native type change uses
([binary-coercible-type-changes.md](binary-coercible-type-changes.md)): `columns` lists the
columns the statement retyped (an empty list for a statement that retyped none; the
`ANALYZE` covers every column either way) and `refreshed` says the `ANALYZE` committed. An
`ANALYZE` that cannot run within the run's lock and statement budgets — another `ANALYZE` or
a `VACUUM` holding the shadow, say — does not stop the run or the swap: the swap goes ahead,
`refreshed` is `false`, `pending` names the `ANALYZE` to run on the table, and `detail` says
the new table has no planner statistics. Run it as the table's owner: the server skips a
table the caller does not own with only a warning, which leaves it without statistics.
A lost table lock or a shadow replaced under its name stops the run instead, with that cause.

A run that only finished a swap an earlier run committed made no `ANALYZE` of its own. It
reads the swapped-in table's row count instead, and reports `pending` when the table has
never been analyzed (or when the read fails); otherwise it reports no `statistics_refresh`.
An absent `statistics_refresh` means the run says nothing about the table's statistics, not
that the table has them; read the field, not the end of `detail`, which is prose.

The old table is dropped once the swap commits. Add `--keep-old` to keep it under its `_old`
name for a rollback window; you drop it yourself when the window ends. The verdict names it:
`detail` gives the name and the statement that drops it, and the JSON verdict carries the same
name as `retained_table`, schema-qualified and quoted, for example
`"public"."_pgsprite_c74da4a21f58f903_old"` for `public.orders`:

```text
detail:    verified 5000 rows in 3 chunks; the retained source is kept as "public"."_pgsprite_c74da4a21f58f903_old"; DROP TABLE "public"."_pgsprite_c74da4a21f58f903_old" removes it with its indexes once it is no longer needed, and a later copy-and-swap of this table is refused until then; the new table was analyzed before the swap, so the planner has its statistics
```

`DROP TABLE` on that name is all the window needs to end: the retained table's renamed indexes,
extended statistics, and identity sequences go with it, an offline run's write fence was
already taken off it, and the sequences behind `serial` columns now belong to the live table, so
they stay. Run it as the table's owner or a role that inherits it, as pg-sprite's own drop
does, and with a `lock_timeout` set if sessions might still hold the retained table, since the
drop waits for `ACCESS EXCLUSIVE`. Until it is dropped, another copy-and-swap of the same table
is refused `copy-and-swap-refused` with cause `resume-row-terminal`, whose `detail` names the
same `DROP TABLE`; once it is, the next one runs.

Every table the route makes or keeps is named from a hash of the source's schema-qualified
name, sixteen lowercase hex digits: the shadow is `_pgsprite_<hash>_new` while a run is
under way or stopped, and the kept table is `_pgsprite_<hash>_old`, with its indexes,
extended statistics, and identity sequences renamed to `_pgsprite_<hash>_old_<hash>`. These
are the engine's tables, not yours to declare: `pull` writes no file for them, and
`schemadiff.ListManagedTables` and `schemadiff.IsEngineRelationName` leave them out of the
tables an orchestrator expects schema files to account for
([how a host hides them](schemabot-integration.md#the-engines-own-tables-in-a-hosts-table-listing)).
Treat `_pgsprite_` as a reserved prefix: a table of your own named in exactly that shape is
treated as the engine's too.

The new table keeps the names the old one's indexes, constraints, and extended-statistics
objects had, and each statistics object stays in its own schema, which can differ from the
table's: `CREATE STATISTICS` without a schema puts the object in the first schema on the
`search_path`. A kept old table's indexes and statistics objects carry derived
`_pgsprite_…_old_…` names, each statistics object in the schema it was in.

The swap renames and moves those statistics objects as the table's owner, so the owner must own
each one and hold `USAGE` and `CREATE` on each one's schema, the table's own included. The
preflight checks this before anything is built and refuses `insufficient-privileges` naming the
object, its schema, and the exact `GRANT` or `ALTER STATISTICS … OWNER TO` to run, rather than
letting the swap roll back after the whole copy; see
[engine-role.md](engine-role.md#extended-statistics-at-the-swap).

## Partitioned tables

A change that rewrites a partitioned table runs on the tree's root, with the same command
line as for a plain table:

```sh
pg-sprite migrate --copy-and-swap --free-disk 40GiB \
  --alter 'ALTER TABLE public.events ALTER COLUMN qty TYPE bigint'
```

The run builds a shadow tree from the root with the change applied, so every partition, at
every depth, takes the root's new shape. It copies each leaf partition from its source
partition in chunks, keeps each leaf's progress in the table's checkpoint row, and verifies
each leaf pair on its own. One swap then renames the root, every partition, and their indexes
under one lock on the whole tree. A live run follows writes to every partition through the
root's slot, and a `--block-writes` run fences the root and every partition. A stopped run
resumes leaf by leaf, and a live run whose slot was lost reconciles each leaf on its own.

The preflight holds the root to every rule a plain table is, judged across its partitions,
and sizes `--free-disk` over the whole tree. It also refuses:

- a partition named as the target; the detail names the root to make the change on
  (`copy-and-swap-partition-target`);
- a key the copy cannot chunk, such as a composite primary key
  (`copy-and-swap-pk-unsupported`);
- a foreign-table partition, a partition in another schema or owned by another role, or a
  partition whose `DETACH PARTITION ... CONCURRENTLY` did not finish;
- more leaf partitions than `--max-partitions` (`copy-and-swap-partition-count`; 256 when
  unset), since the swap holds a lock on every partition at once and each takes a slot in the
  server's lock table;
- a member of an inheritance tree (`copy-and-swap-partitioned`).

Every cause is listed in [refusal-classes.md](refusal-classes.md#copy-and-swap-refused-keyed-on-copyswaprefusalcause),
and the design is [partitioned-copy-swap-design.md](partitioned-copy-swap-design.md).

## Stop, resume, and start over

A live run killed with `SIGKILL` partway through its copy, found with `status`, resumed with
the same command, and checked with `reap --dry-run`:

![pg-sprite copy-and-swap killed during its copy, then status, the resume, the catalog, and reap --dry-run](demos/copy-swap-resume.gif)

| You want to | Do this |
| --- | --- |
| Stop a running change | Press Ctrl-C, or send `SIGTERM`, once. The run saves where its copy reached and exits. The table keeps its fence (offline) or its replication slot (live) until you resume or start over. |
| Find a stopped run | Run `pg-sprite status`. It lists every run with a checkpoint row that has not finished: its table, statement, phase, and last save, the WAL its slot retains or the write fence it left, and the resume and discard commands for it. `pg-sprite reap --dry-run` also names the run that owns each slot it keeps. See [Find stopped copy-and-swap runs](cli.md#find-stopped-copy-and-swap-runs). |
| Resume it | Run the same command again — `--copy-and-swap` included, since the resume is a copy-and-swap run too — with `--block-writes SCHEMA.TABLE` if the run blocked writes. It prints `attempting to resume a stopped copy-and-swap run` on stderr, with the table, the phase it resumes from, and when the stopped run last saved; the table lock and the preflight then decide whether it goes ahead, and a refused resume reports its verdict as usual. A resume that goes ahead continues from where it stopped; unless the slot was lost, nothing is copied twice. If a live run's replication slot is gone or the server reports it lost (after a failover, or when the server drops a slot that retained too much WAL), or a reconcile stopped partway, the resume reconciles first, with no flag needed: it creates a new slot, compares every landed chunk against the source, recopies only those that differ, and then continues. The comparison takes time in proportion to the rows already copied ([ST-4](invariants.md#st-4--slot-loss-is-a-modeled-state-transition-not-a-crash)). |
| Start over | Run the same command (again with `--copy-and-swap`) plus `--restart SCHEMA.TABLE`, naming the table exactly. pg-sprite discards the shadow, the fence or slot, and the saved progress, then runs from the beginning. `--restart` applies to `migrate --alter` only: `migrate --desired` rejects it, because there the derived plan, not you, decides which run the flag would discard. A stopped `--desired` copy resumes when you run the plan again; to start it over, run the stopped statement with `migrate --alter --copy-and-swap --restart SCHEMA.TABLE` first. The failed run's detail numbers the statement that stopped ("planned statement N of M"), and `pg-sprite diff --desired FILE --sql` prints the plan's statements. |
| Abandon it | Run `pg-sprite discard SCHEMA.TABLE`, naming the table exactly as `--restart` does. pg-sprite drops the shadow, the fence or slot and publication, and the saved progress, and does not run the change: the table keeps its shape and rows, and takes writes again if the run blocked them. It is refused while a run is in progress and once the run's swap has committed, when the change is already live and the same command finishes it. See [Abandon a stopped copy-and-swap run](cli.md#abandon-a-stopped-copy-and-swap-run). |
| Recover from a table changed by hand | Changing the table yourself while a run is in progress or stopped — adding a column or an index, say, or changing its grants or comment — leaves the shadow describing a table that no longer exists, so the run cannot go on. A run in progress stops at its cutover with `cutover-schema-drift` (or `cutover-fidelity-drift`), and running the same command again is refused with `resume-source-changed` (exit 2, class `environmental`). Both refusals' detail names what the run leaves — the shadow table, the fence, or the replication slot (which keeps WAL until it is dropped) and its publication, and the saved progress — and the two ways past it: run the same command with `--restart SCHEMA.TABLE`, which builds a fresh shadow from the table as it is now and so keeps what you changed, or `pg-sprite discard SCHEMA.TABLE`. A change made to the shadow table itself is refused as `resume-row-mismatch` instead: that is not a change pg-sprite expects anyone to make, so read the catalog before starting over. |
| Recover from bad data | When the server rejects a row under the new type or a constraint, the run reports `code: data-fault` and tries to abandon itself. Follow the verdict's detail: if it says the run was abandoned, nothing is left behind, so fix the data or the statement and run it again. If it says the run could not be abandoned, the shadow and the fence or slot remain, so fix the data or the statement and run it with `--restart SCHEMA.TABLE`, or abandon it with `pg-sprite discard SCHEMA.TABLE` (`Runner.Discard`). A rejection that names one of the server's own catalogs in `pg_catalog`, such as another session creating a table of the same name at the same moment, is not bad data: the run reports `code: execution-failed`, leaves the checkpoint row, the fence or slot, and the shadow in place, and running the same command again resumes it. |

```sh
pg-sprite migrate --copy-and-swap --free-disk 50GiB --block-writes public.order_archive --restart public.order_archive \
  --alter 'ALTER TABLE public.order_archive ALTER COLUMN amount TYPE numeric(12,2)'
```

A stopped live run keeps its replication slot, and the slot keeps WAL on the server. Resume it,
start it over, or discard it promptly rather than leaving it; `pg-sprite status` shows how much
WAL it holds. On a server with every replication slot in use, the stopped run's slot is one of
them: resume the run, which needs no slot beyond its own, or discard it first, which frees the
slot a `--restart` or another run then takes. Do not drop a `pgsprite_` slot by hand.

A stopped offline run keeps its write fence, whether it stopped cleanly or was killed, so the
table stays offline for writes until you resume or discard it. The fence keeps the shadow a
true copy of the table; it is not left behind by mistake. The application's writes fail with a
hint that names the table and both ways out:

```text
ERROR:  public.orders is quiesced for a copy-and-swap schema change; the write is refused
HINT:  A pg-sprite copy-and-swap blocks writes to public.orders until the run finishes, and the block stays when the run stops or is killed. If no run is in progress, finish it by running the same pg-sprite migrate again with --block-writes public.orders, or abandon it with pg-sprite discard public.orders.
```

A run resumes only in the mode it started in. Running the stopped statement again without
`--block-writes` after an offline run, or with it after a live run, is refused with cause
`resume-mode-mismatch` (class `environmental`) before anything changes, and the detail names the
flag to add or drop and `pg-sprite discard SCHEMA.TABLE`. The fence or slot of the stopped run
stays as it was.
