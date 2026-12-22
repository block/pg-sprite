# Invalid-index recovery

This is the operator runbook for the native path's invalid-index outcomes: an invalid
index (`pg_index.indisvalid = false`) that the executor found, or left, under the name a
`CREATE INDEX CONCURRENTLY` asked for. The executor's typed outcome
(`*executor.InvalidIndexError`) points here; this page says what each state means, which
states the executor recovers from on its own when asked, and what the remaining ones
license you to do — and, just as importantly, what they do not.

## What an invalid index is

A `CREATE INDEX CONCURRENTLY` build that fails after registering its catalog entry leaves
the index in place, marked invalid. No query ever uses it. Once the build has marked it
ready (`pg_index.indisready`), **every write still maintains it**, and a unique one
rejects writes that duplicate its key. A build that failed before that point leaves an
entry no write touches. `InvalidIndexError.Ready` says which one you have, or
`ReadinessUnknown` when the refusal came before any statement read the entry. It cannot
heal on its own — it stays invalid until someone drops it or rebuilds it (`REINDEX INDEX
CONCURRENTLY`). The same marking is also, transiently, the normal state of a **healthy
build still in progress**: an in-flight `CREATE INDEX CONCURRENTLY` is invalid until it
finishes. That ambiguity is the entire reason this page exists — "invalid" alone does not
tell you whether the entry is abandoned debris or someone's build that is about to
succeed.

## How the executor tells the states apart

The build itself never drops anything. Before it starts, it reads one catalog snapshot
for an invalid index under the requested name in the target schema and classifies it by
proof strength, strongest first:

1. **A backend is visibly building it** — `pg_stat_progress_create_index` names the
   entry's OID. The build is in flight; nothing here is debris.
2. **It sits on a different table** — `pg_index.indrelid` is not the target table. It
   is not this change's to remove, whatever its state.
3. **The server will not drop it concurrently** — it is a partitioned table's index
   (`relkind = 'I'`; invalid by design until every partition has an attached index), an
   index partition (`relispartition`), or a constraint's index (`pg_constraint.conindid`).
   None of these is debris a failed `CREATE INDEX CONCURRENTLY` can leave, and none can be
   removed with `DROP INDEX CONCURRENTLY`, so the executor refuses rather than quarantine
   an entry it could never drop.
4. **This role cannot see whether it is being built** — `pg_stat_progress_create_index`
   hides the target of another role's command from a reader without
   `pg_read_all_stats` (the row is there, its `index_relid` is `NULL`), and the view
   records nothing at all when activity tracking is off. The executor reads its own
   session's `track_activities` as the proxy for the server's: the setting is
   per-session, so a builder that switched it off individually is not detectable — that
   is one of the reasons the automatic recovery proves abandonment under a lock instead of
   trusting the view. A silent progress view is only evidence when nothing is hidden and
   tracking is on.
5. **It is abandoned** — on the target table, droppable, no visible builder, nothing
   hidden, tracking on. Nobody is building it; nobody ever will.

After its own failed build, the executor proves its backend stopped and applies the same
reading to whatever it finds under the build's name. A build also refuses, with the same
classification, when the target table carries **quarantined debris** — an entry a previous
recovery renamed to `pgsprite_abandoned_<oid>` and then failed to drop — so debris the
requested name no longer reveals is still reported, not silently built beside; the
recovery with the same statement sweeps it.

## The states

| State (`Cleanup` sentinel) | Outcome code | Executor recovers? | What you do |
| --- | --- | --- | --- |
| This build's own leftover (`ErrBuildLeftInvalidIndex`) | `invalid-index-own-leftover` | **Yes** — `RebuildAbandonedIndex` | Call the recovery, or drop it yourself (below) |
| Another backend's build in flight (`ErrInvalidIndexBuildInFlight`) | `invalid-index-build-in-flight` | No — refuses | **Wait.** The error names the backend PID |
| Abandoned on the target table (`ErrAbandonedInvalidIndex`) | `invalid-index-abandoned` | **Yes** — `RebuildAbandonedIndex` | Call the recovery |
| On a different table (`ErrInvalidIndexOnOtherTable`) | `invalid-index-other-table` | No — refuses | Recover it from that table's own change, or inspect it yourself |
| Not droppable concurrently (`ErrInvalidIndexNotDroppable`) | `invalid-index-not-droppable` | No — refuses | Attach the missing partition indexes, or drop it with a plain `DROP INDEX` as a deliberate decision (below) |
| Builder unobservable by this role (`ErrInvalidIndexBuilderUnobservable`) | `invalid-index-builder-unobservable` | **Yes** — `RebuildAbandonedIndex` proves it under the table lock | Call the recovery, or grant the role `pg_read_all_stats` and retry the build |
| Unproven (anything else, incl. `ErrAbandonmentUnproven`, `ErrTargetIdentityChanged`) | `invalid-index-unproven` | No — fails closed | Investigate before touching anything (below) |

`(*InvalidIndexError).Recoverable()` is the programmatic form of the third column.

One build failure outranks the table: a build that failed on the table's **rows** — a
unique index over duplicate values (SQLSTATE `23505`), or an index expression that raises
on a row (class `22`) — reports `data-fault` whatever it left, and `Recoverable()` is
false. The fault is the data, not the leftover: a rebuild meets the same rows and fails the
same way, leaving a new invalid index behind. The `Cleanup` sentinel still says what the
build left, and the server error stays in the chain (`errors.As` to `*pgconn.PgError`;
for `23505` its `Detail` names the duplicated key). See
[a build that failed on its rows](#a-build-that-failed-on-its-rows-data-fault).

A build that failed because the server ran out of a **resource** — a full disk (`53100`),
out of memory (`53200`), or a configured limit such as `temp_file_limit` (`53400`) —
outranks the table the same way: it reports `resource-exhausted`, and `Recoverable()` is
false. A rebuild hits the same limit until an operator frees the resource or raises the
limit. See [a build that ran out of a resource](#a-build-that-ran-out-of-a-resource-resource-exhausted).

Every invalid-index error carries the build failure that left the entry, when there is
one, in its message as well as in the chain, so the server's error reaches the log.

## The automatic recovery: `RebuildAbandonedIndex` and `DropAbandonedIndex`

`executor.RebuildAbandonedIndex` takes exactly the statement `BuildIndexConcurrently`
takes, under the same budget, and is the recovery the recoverable states name. It needs a
pool **one connection larger** than the build does (its inspection session stays open
across the build's own two) and refuses a smaller one with `ErrPoolTooSmall` instead of
waiting on the pool. It is safe because the removal is **proven, not named** — PostgreSQL
drops by name, and a name alone can never prove which entry it will hit
([LK-5](invariants.md#lk-5--an-index-is-dropped-only-by-proven-identity-under-the-lock-that-excludes-its-builder)):

1. Under a bounded `SHARE UPDATE EXCLUSIVE` lock on the target table — the lock every
   concurrent index command (`CREATE`, `DROP`, `REINDEX ... CONCURRENTLY`) holds for its
   whole life, so holding it proves no build, drop, or reindex of any index on the table
   is in flight, *including one this role could not see* — the entry is re-verified by
   OID (still under the requested name, still invalid, still on this table — by OID and
   by schema — still droppable, no visible builder) and renamed to
   `pgsprite_abandoned_<oid>`. The lock wait is bounded (five seconds); if the lock is not
   granted within the bound, the recovery reports a `*BudgetError` (`CauseLock`) and
   touches nothing. That is what a hidden in-flight build looks like from here: it holds
   the lock, so the proof cannot be taken, so nothing is dropped. A table renamed, dropped,
   or moved to another schema since the observation fails closed as
   `ErrTargetIdentityChanged`. A proof that stops before its rename commits — on its
   own refusal or on the caller's cancel — rolls its transaction back detached from that
   cancel and within five seconds (`sessionCleanupTimeout`); a rollback that cannot
   finish in that time closes its session instead of returning it to the pool. Those five
   seconds bound how long the recovery waits, not how long the server holds the proof's
   `SHARE UPDATE EXCLUSIVE` lock: a server that never hears the session close keeps it.
   So the proof's transaction also sets `idle_in_transaction_session_timeout` to five
   seconds, and the server ends a session left idle in it that long, which aborts the
   transaction and releases the lock even while the network is still down.
2. The rename commits, and every invalid index on the table whose name is *exactly* its
   own quarantine name is dropped with `DROP INDEX CONCURRENTLY`, each re-verified by OID
   immediately before and after. The quarantine name can belong to nothing but the entry
   it was derived from, so a drop by that name is a drop by identity. Because the sweep
   keys on the name pattern, a recovery that dies between rename and drop leaves debris
   the next recovery removes on its own; an operator's own index that merely starts with
   the prefix is never matched. Each drop waits for its lock under the same five-second
   bound — a drop cancelled mid-wait leaves the entry exactly as it was, so unlike the
   build it can afford one — and a quarantined entry that has meanwhile become one the
   server will not drop concurrently is **skipped**, reported, and left for an operator,
   so one such entry never blocks every later recovery on the table.
3. The requested build runs exactly as `BuildIndexConcurrently`.

The proof's lock, every drop, and the build share **one** overall budget: what a drop
spends is deducted from what the build gets, so a recovery over a table with several
quarantined entries still finishes within the budget the caller gave it — or reports
`*BudgetError` when what remains is too little to start the next statement. In caller-owned
mode the caller's cancellation bounds the statements, as for the build; the lock waits keep
their five-second bound in either mode.

When the caller's context ends while a `DROP INDEX CONCURRENTLY` runs, the client gives up at
once, but the server stops the statement only when a cancel request reaches it. So before
it returns, the recovery cancels that drop's backend itself — by its pid, and only while
that backend still runs this drop — waits until `pg_stat_activity` shows it stopped, and
reads the entry back by OID, on its own session, detached from the ended context and capped
at five seconds (`sessionCleanupTimeout`). A recovery stopped mid-drop therefore returns at
most five seconds after the stop, in caller-owned mode too, and leaves no drop running.
The drop's own session, cut off mid-statement, is closed at once rather than reset and
returned to the pool, so its cleanup waits on no network round trip and adds nothing to
that bound.

An entry still there is named in the error as the catalog names it, with the
`DROP INDEX CONCURRENTLY` that removes it, and the error still matches the stop
(`cancelled-by-caller`). An entry the drop removed before the cancel reached it is
reported dropped, and the recovery still returns the stop, without starting its next step.
When the drop's backend cannot be shown stopped, or the entry read back, within the five
seconds, the error says the entry was not shown removed and that its drop may still be
running. Every caller of the recovery gets this: `RebuildAbandonedIndex`,
`DropAbandonedIndex`, a concurrent build step's own recovery of its debris (the online
attach, the partitioned key and index builds), and a partitioned unique build's unwind.

`executor.DropAbandonedIndex` takes the same statement and budget and performs steps 1
and 2 — the same proof, quarantine, and drops — but stops before step 3. Its report
therefore leaves `Build` zero, and it needs two pool connections rather than three: its own
session and one drop session. Use it when cleaning up after a cancelled apply that must not
resume the requested schema change.

The recovery refuses, touching nothing, on a visible in-flight build (of the requested
entry or of a quarantined one), another table's entry, or an entry the server will not
drop concurrently, and fails closed with `ErrAbandonmentUnproven` if the entry changes
between two verification points or a drop leaves it in place. It never removes a valid
index: a valid index under the name is not debris, the recovery has nothing to remove, and
the build fails on the name exactly as it would without the recovery; a quarantined entry
that became valid (`REINDEX INDEX` in place) is likewise no longer a candidate.

The `IndexRecoveryReport` it returns lists what it dropped (`Dropped`: schema, quarantine
name, OID, drop duration), what it stepped over (`Skipped`: schema, quarantine name, OID),
the whole recovery's `Duration` — set on a refusal as well as on success, so a caller that
sized the budget as a lease window can see what was actually spent either way — and carries
the verified build report.

## Recovering by hand

### This build's own leftover (`ErrBuildLeftInvalidIndex`)

The executor proved it: the build failed (or reported success but failed the validity
verification), the build's own backend provably stopped, and one catalog snapshot then
found an invalid index under the build's name on the exact table (by OID) the build was
admitted against, with no builder observable. No other actor can have an in-flight build
under this name — the invalid entry itself occupies the name.

`RebuildAbandonedIndex` is the recovery. The manual equivalent is the statement the
error names:

```sql
DROP INDEX CONCURRENTLY "schema"."index";
```

`CONCURRENTLY` matters: a plain `DROP INDEX` takes an `ACCESS EXCLUSIVE` lock on the
table and blocks all reads and writes while it waits. After the drop, the original change
can be retried.

### A build that failed on its rows (`data-fault`)

The build's own failure was the server rejecting the table's rows: duplicate values under
a unique index (`CREATE UNIQUE INDEX CONCURRENTLY`, which `migrate` also runs for
`ADD UNIQUE` and `ADD PRIMARY KEY` on a plain table), or an index expression that raised
on a row. The outcome code is `data-fault`, and `Recoverable()` is false: until the rows
are corrected, `RebuildAbandonedIndex` — or a drop and a rerun — meets the same rows, fails
the same way, and leaves a new invalid index behind. The error still reports what the
failed build left; when that is its own leftover (`ErrBuildLeftInvalidIndex`), it occupies
the name and a rerun is refused until it is gone. Rows already in the table fail the
build's first scan, before the entry is ready, so that leftover rejects no writes (`Ready`
is `ReadinessNotReady`). A duplicate written while the build ran is caught later, after
the entry is ready, and then the leftover goes on rejecting writes that duplicate its key
until it is dropped:

1. Find and correct the rows. The verdict's `sqlstate` and `server_error` name the
   violation; a library caller's `*pgconn.PgError` also carries the server's `Detail`,
   which for a unique violation names one duplicated key. Look for every duplicate, for
   example with `SELECT email, count(*) FROM t GROUP BY email HAVING count(*) > 1`.
2. Drop the leftover with the statement the error names, `DROP INDEX CONCURRENTLY
   "schema"."index"` — or, once the rows are corrected, let `RebuildAbandonedIndex` drop it
   and build in one call.
3. Run the change again.

Run it again only after both steps. Until the rows are corrected and the leftover dropped, a
rerun is refused before the build as `invalid-index-abandoned`, which is recoverable, and
`RebuildAbandonedIndex` on it scans the table, fails on the same rows, and returns
`data-fault` again.

An entry the run could not prove its own is reported with the same code; follow its
state's section below before removing anything.

A partitioned table's index build differs once the rows are corrected. Each partition's
index is built under a name of its own, and when the run proved the failed build's
invalid index its own, the verdict names it and the partition whose rows broke it, in
`partitioned_index_fault` (`index`, `partition`, and `resumable: true`). A unique build
then removes that index itself before it returns, with the parent's index and the
partition indexes attached to it, since PostgreSQL would copy the parent's invalid unique
index onto every partition created later; `unwound: true` says nothing remains, and the
rerun once the rows are corrected starts from the beginning. When `remaining` lists
indexes the removal could not drop, and for a build that is not unique, correct the rows,
then run the same statement again: the rerun is not refused, it proves the failed build's
index abandoned, drops it, builds it again, and resumes from what remains. Dropping it
first with `DROP INDEX CONCURRENTLY` also works. Partitions are built one at a time and
the build stops at the first fault, so a later partition whose rows also break the index
stops the rerun the same way. A partitioned table's key build (`ADD PRIMARY KEY` or
`ADD UNIQUE`) whose partition holds duplicate rows reports the same field with
`unwound: false` and no `remaining`: it gives the parent its constraint only in its last
step and removes nothing, so the partitions that got the key before the stop keep their
constraints and the failed build's invalid index stays on the partition, and the rerun
once the rows are corrected handles it the same way.

### A build that ran out of a resource (`resource-exhausted`)

The build's own failure was the server running out of a resource or hitting a configured
limit (SQLSTATE class `53`): a full disk, no memory left, or a limit such as
`temp_file_limit`, which a large index build's sort reaches when it spills to temporary
files. The outcome code is `resource-exhausted`, and `Recoverable()` is false: until the
resource is freed or the limit raised, `RebuildAbandonedIndex` meets the same limit and
leaves a new invalid index behind. The error names the server's message, which says which
resource ran out.

A full disk (`53100`) or out of memory (`53200`) can come from other sessions' load, so it
may clear without an operator, for example once space frees up. The executor stops rather
than retry, since each retry can fill the disk again. Check the resource first: free disk
space (`df`, or the platform's storage metric) and memory against what the build needs. If
it has recovered, skip to step 2 and the build can succeed; if the build alone exhausts it,
or the limit is a configured one such as `temp_file_limit`, it fails the same way until you
act:

1. Free the resource or raise the limit. For `temp_file_limit`, raise it for the role the
   build runs as, or raise `maintenance_work_mem` so the sort spills less.
2. Drop the leftover with the statement the error names, or let `RebuildAbandonedIndex`
   drop it and build in one call.
3. Run the change again.

An entry the run could not prove its own is reported with the same code; follow its
state's section below before removing anything.

### Another backend's build is in flight (`ErrInvalidIndexBuildInFlight`)

The error names the backend PID. Dropping the entry would destroy a healthy build that may
be hours in. **Wait** — either for it to finish (the entry becomes valid and your change
becomes a no-op or a name collision) or for it to fail (the entry becomes abandoned debris
and the next attempt recovers it). To watch it:

```sql
SELECT p.pid, p.phase, p.blocks_done, p.blocks_total, a.query_start
  FROM pg_stat_progress_create_index p
  JOIN pg_stat_activity a ON a.pid = p.pid
 WHERE p.index_relid = 'schema.index'::regclass;
```

### The entry is on a different table (`ErrInvalidIndexOnOtherTable`)

An invalid index under the requested name exists in the target schema, but on another
table (the error names it). It is not this change's to remove: recover it from that
table's own change, or — as a deliberate human decision, knowing your environment's
actors — confirm no build is running on it and drop it with `DROP INDEX CONCURRENTLY`.

```sql
SELECT n.nspname, c.relname, i.indisvalid, t.relname AS table_name
  FROM pg_index i
  JOIN pg_class c ON c.oid = i.indexrelid
  JOIN pg_class t ON t.oid = i.indrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'schema' AND c.relname = 'index';
```

### The server will not drop it concurrently (`ErrInvalidIndexNotDroppable`)

An invalid index under the requested name exists on the target table, but it is a
partitioned table's index, an index partition, or a constraint's index. It is not a failed
build's debris, and `DROP INDEX CONCURRENTLY` refuses all three, so the recovery refuses
too — quarantining it would only strand it under a name nobody asked for. The common case
is a partitioned index awaiting its partitions: attach them (`ALTER INDEX … ATTACH
PARTITION`) and the entry becomes valid on its own. Removing one is a plain `DROP INDEX`
under an `ACCESS EXCLUSIVE` lock — a deliberate human decision, never the recovery's; for
a partitioned table's index, that decision is the reviewed plan's or the operator's
`DROP INDEX` under `--allow-destructive` (see [An unfinished partitioned index build](#an-unfinished-partitioned-index-build)).

```sql
SELECT c.relkind, c.relispartition,
       EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = c.oid) AS backs_constraint
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'schema' AND c.relname = 'index';
```

### An unfinished partitioned index build

A partitioned index build that is killed or crashes leaves the parent's `ON ONLY` index
invalid, with the partitions it finished attached under it. PostgreSQL clones that index,
valid, onto every partition created or attached afterwards, so a leftover unique index
rejects writes on each new partition even though nobody asked for the index any more.
Finish the build, or roll it back in one of two ways:

- **Finish it.** Run the same `CREATE INDEX` again (`migrate --alter`, or `migrate
  --desired` with a file that still declares the index): the build resumes from the
  partitions already attached.
- **Roll it back.** Remove the index from the desired file and run the reviewed plan:
  `diff --desired` plans the `DROP INDEX` with execution
  `unfinished-partitioned-index-drop`, and `migrate --desired --expect-fingerprint …
  --allow-destructive SCHEMA.TABLE` drops it without `--accept-blocking`, with every
  partition index attached under it, once it has proven no build of it is running
  ([how, and what each stop means](partitioned-index-build-design.md#rolling-back-an-unfinished-build)).
- **Roll it back with one statement.** `migrate --alter "DROP INDEX schema.index"
  --allow-destructive SCHEMA.TABLE`, naming the partitioned table, runs the same proven
  drop with the same stops, again without `--accept-blocking`, and exits 0 with outcome
  `executed`; the definition it checks under the lock is the one it reads just before.
  An `--accept-blocking` that names the table is checked but not needed: the run still
  takes the proven drop and exits 0, not 3. Without `--allow-destructive` it is refused
  with `destructive-change` (exit 2) and the index's usage evidence, and nothing is
  dropped; a stop on the table's lock or a build in flight is a failed verdict (exit 1)
  carrying `table-lock-held` or `invalid-index-build-in-flight`. Add `--dry-run` to see
  the refusal or, acknowledged, the plan with execution `unfinished-partitioned-index-drop`
  first. Submit the plain form: `DROP INDEX CONCURRENTLY` is refused, since PostgreSQL
  rejects it for a partitioned index.

A build that is stopped (`cancelled-by-caller`, or `cancelled-externally` for a partition's
build cancelled from outside) is not killed: the rerun recovers the interrupted partition's
invalid index, and a unique build first removes its `ON ONLY` indexes that no partition
index is attached to. One it kept or could not remove is named in the error with the plain
`DROP INDEX` that finishes the rollback above
([a stopped unique build](partitioned-index-build-design.md#a-stopped-unique-build)).
The online attach does the same for the index it builds on a table to attach that is itself
partitioned ([in an online attach](partitioned-index-build-design.md#in-an-online-attach)).
A build whose table lock was lost (`invariant-violation`, matching `dbconn.ErrTableLockLost`)
drops nothing at all, a unique build's data-fault unwind included; its error, a
`*PartitionedIndexLockLostError`, lists in `Leftovers` each invalid index the build left,
its unattached `ON ONLY` indexes and the failed partition build's own, with the exact
`DROP INDEX` (or `DROP INDEX CONCURRENTLY` for a partition's index) in `Drop`. The
`--json` verdict carries the same list in `partitioned_index_lock_lost.remaining`, each
entry with `index`, `table`, `drop`, and `partitioned: true` for an `ON ONLY` index. A
`DROP INDEX` on an `ON ONLY` index also drops the partition indexes attached under it, so
backing out discards the partitions already built, and a rerun keeps them. Find what
ended the lock session first, then finish the build by rerunning it or back out with those
statements.

Rolling back leaves two kinds of partition index behind, since neither is attached to the
parent's: a partition index the killed build had built under its derived name but not yet
attached, valid, and the invalid debris of a partition's concurrent build the kill
interrupted. A valid one enforces its definition on its partition and a unique one still
rejects duplicates there. The derived name is `<index>_p<partition oid>`, with the
partition's own OID; when that would pass 63 bytes, the index name is cut short and an
8-character digest of it is inserted before `_p<partition oid>`.

The query below lists **candidates**, not indexes to drop: every index on every partition
of the tree, nested ones included, that is attached to no parent index and whose name ends
in its own partition's `_p<oid>`. An index someone created by hand can match. Drop a
candidate with `DROP INDEX CONCURRENTLY` only once no build is running on the table, and
only when its name is the derived name of the index you rolled back (the whole name, or its
cut-short prefix and digest) and its definition is that index's definition on that
partition:

```sql
SELECT format('%I.%I', tn.nspname, t.relname) AS partition,
       format('%I.%I', cn.nspname, c.relname) AS index,
       i.indisvalid,
       pg_get_indexdef(c.oid) AS definition
  FROM pg_partition_tree('schema.table'::regclass) p
  JOIN pg_class t ON t.oid = p.relid
  JOIN pg_namespace tn ON tn.oid = t.relnamespace
  JOIN pg_index i ON i.indrelid = t.oid
  JOIN pg_class c ON c.oid = i.indexrelid
  JOIN pg_namespace cn ON cn.oid = c.relnamespace
 WHERE p.level > 0
   AND NOT c.relispartition
   AND right(c.relname, length('_p' || t.oid)) = '_p' || t.oid;
```

A run stopped with `table-lock-held` names the session holding the table's advisory lock;
`pg-sprite status` shows a pg-sprite run on the table. A run stopped with
`invalid-index-build-in-flight` names the backend whose build it saw; this query shows
every index build on the tree and who runs it:

```sql
SELECT a.pid, a.usename, a.application_name, a.state, a.query_start, p.phase,
       p.relid::regclass AS table_name, p.index_relid::regclass AS index_name
  FROM pg_stat_progress_create_index p
  JOIN pg_stat_activity a ON a.pid = p.pid
 WHERE p.relid IN (SELECT relid FROM pg_partition_tree('schema.table'::regclass));
```

A build someone runs by hand, statement by statement, shows in neither while it sits
between two statements, holding no lock: the drop then succeeds, and that build's next
`ALTER INDEX ... ATTACH PARTITION` fails because the parent's index is gone. Before rolling
back, make sure no one is building the index by hand.

### This role cannot see the builder (`ErrInvalidIndexBuilderUnobservable`)

The entry is on the target table and no builder is *visible*, but the executor's role
either saw a progress row it could not read (another role's command, no
`pg_read_all_stats`) or runs with `track_activities` off, so the silence proves nothing.
Two ways forward:

- `RebuildAbandonedIndex` does not need to see the builder: a hidden build holds the
  table lock, so the proof lock is either granted (nobody is building — the entry is
  removed) or reported as a lock budget (somebody is — nothing is touched). This is the
  way forward whenever the cause is `track_activities = off` — a server-wide setting on
  some managed platforms — because no grant makes an untracked build visible.
- When the cause is a hidden row, grant the executor's role `pg_read_all_stats` and retry
  the build; the outcome becomes in-flight or abandoned. The grant does nothing for the
  tracking-off case.

### The catalog state could not be proven (`invalid-index-unproven`)

Everything else fails closed into this state: the build's backend could not be proven
stopped (the verdict's deadline expired), the catalog inspection itself failed, the target
table was dropped or replaced while the build ran (`ErrTargetIdentityChanged`), or a
recovery found the entry changed between two of its verification points
(`ErrAbandonmentUnproven`). The executor is telling you it knows nothing beyond "a
leftover may exist" — the index under that name, if any, may equally be valid and in
production use.

Do not drop anything on the strength of this error. Run the queries above yourself:
establish whether an index under the name exists and whether it is invalid, then whether
any live session is building it. Only a confirmed invalid entry with no live build is a
candidate for `DROP INDEX CONCURRENTLY` — and if the target table was replaced, first
establish which table the entry actually sits on (`indrelid`). An entry left under a
`pgsprite_abandoned_<oid>` name is a quarantined entry whose drop did not complete; the
next `RebuildAbandonedIndex` on that table sweeps it, and until then any plain build on
the table refuses, naming the debris. A quarantined entry the recovery reports as
`Skipped` is one the server will not drop concurrently (see the not-droppable state
above); it stays until an operator decides.

## Why not just retry?

The executor refuses to build over an invalid entry under its requested name, so a retry
without recovery returns the same outcome. This is deliberate: a fresh build cannot reuse
the name while the entry occupies it, and removing the entry needs the proof
`RebuildAbandonedIndex` carries — a build that dropped by name on its way in could take
another actor's index with it.
