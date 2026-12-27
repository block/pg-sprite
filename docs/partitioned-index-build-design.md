# Partition-aware index builds on a partitioned parent

_Status: implemented. The `pkg/statement` edits, `executor.BuildPartitionedIndex`, and the planner, preflight, migrate, diff, and plan report wiring below ship together. Tracks [block/pg-sprite#34](https://github.com/block/pg-sprite/issues/34)._

## Problem

PostgreSQL cannot run `CREATE INDEX CONCURRENTLY` on a partitioned table, and a
plain `CREATE INDEX` on one builds every partition's index while holding a lock
that blocks writes to the whole tree. Before this flow, pg-sprite refused both
(`parent-concurrent-index-build`, `parent-blocking-index-build`, RF-6), so a
schema change that adds an index to a partitioned table could not run at all.

PostgreSQL documents an online alternative (the "Partition Maintenance" section
of the partitioning chapter):

1. `CREATE INDEX name ON ONLY parent ...` creates the parent's index without
   building anything. It is marked invalid, because no partition has an index
   attached to it yet.
2. On each partition, `CREATE INDEX CONCURRENTLY` builds a matching index.
3. `ALTER INDEX name ATTACH PARTITION partition_index` attaches each one. Once
   every partition has an attached index, PostgreSQL marks the parent's index
   valid on its own.

This document specifies how pg-sprite runs that flow.

## What the flow does

The flow takes one `CREATE INDEX` whose target is a partitioned table, and ends
with the parent's index valid and every partition's index attached to it. It
accepts the statement with or without `CONCURRENTLY` and with or without
`ON ONLY`: `pg_get_indexdef` prints a partitioned index as `ON ONLY`, so that is
the form a desired-schema diff produces. Every form is a request for a complete,
valid index on the whole tree. An operator who wants only the parent's invalid
index runs `CREATE INDEX ... ON ONLY` directly.

The flow refuses a `TABLESPACE` clause before it creates anything
(`ErrPartitionedIndexTablespace`). A partition's index is built from the
definition `pg_get_indexdef` prints for the parent's index, which never names a
tablespace, so the clause would place the parent's index and leave every
partition's index in the default tablespace, while a partition added later
inherits the parent's. A partition's tablespace is chosen when the partition is
created.

### Steps

Under the advisory table lock (`dbconn.AcquireTableLock`, LK-1), so a second
pg-sprite run on the same parent is refused:

1. **Parent index.** If no index with the requested name exists on the parent,
   create it with `CREATE INDEX name ON ONLY parent ...`. It builds nothing, but
   takes a `ShareLock` on the parent until its transaction commits, so it waits
   for open writers under the step's `lock_timeout` and then blocks new writers
   for one catalog insert. An index already under the name is resumed only when
   it is a partitioned index (`relkind = 'I'`) whose definition matches the
   request; anything else under the name is refused.
2. **Each partition, recursively.** List the parent's direct partitions through
   `pg_catalog.pg_inherits`. For each one that has no index attached to the
   parent's index:
   - A **sub-partitioned** partition gets its own `ON ONLY` index under the
     derived name, is processed recursively, and then has that index attached.
   - A **leaf** partition reuses a matching index (see "Adopting an existing
     index") or gets one built with the concurrent index build executor
     (`buildIndexConcurrently`) under the derived name, and then attaches it.
   - A **foreign table** partition cannot carry an index, so the flow refuses the
     tree before step 1 (`ErrForeignTablePartition`).
   - A partition whose `DETACH PARTITION ... CONCURRENTLY` did not finish is
     left out by the server when it attaches an index, so the flow refuses the
     tree before step 1 (`ErrPartitionDetachPending`), and the attach step's
     proof treats such a partition as no longer in the tree.
   - A **unique** index must contain the partition key of every partitioned
     table in the tree among its plain key columns, each under the key's
     collation and with the equality operator of the key's operator class.
     PostgreSQL checks each partitioned table only when that table gets its
     index: on the parent a mismatch is refused at step 1, which creates
     nothing, but on a sub-partitioned partition only at that partition's step,
     after the parent's invalid index exists, and a rerun would resume into
     that index and fail at the same step. So the flow checks every level
     once, after the first tree read and before step 1, and refuses a mismatch
     with nothing created (`*UniqueIndexPartitionKeyError`, wrapping
     `ErrUniqueIndexPartitionKey`; `Missing` names each table, as `Schema` and
     `Table`, the columns its key lacks, in key order, and in `Mismatched` the
     columns it names only under another collation or equality operator, each
     with the `Mismatch` and the key's collation or operator class as `Want`).
     `migrate` maps it to
     an `unsupported-statement`, `by-design` refusal. A dry run reads the same
     keys and reports the same refusal; a host that plans through the library
     calls `migrate.AdmitPartitionedUniqueIndex` with a pool from `pkg/dbconn`.
     A desired-state plan never reaches this check: building the desired table
     on the scratch schema runs the server's own check first, and the run stops
     with that server error before anything executes.

     The check matches columns by exact name, then compares, as PostgreSQL's
     `DefineIndex` does, the element's collation (the one it names, else the
     column's) with `pg_partitioned_table.partcollation`, and the btree
     equality operator of the element's operator class (the one it names,
     else the default btree class of the column's type) with the equality
     member of the key's operator class family in `partclass` (hash equality
     for hash partitioning, btree equality otherwise). A collation or operator
     class the element names resolves as the server resolves it on the
     request's `search_path`. What the check cannot resolve as the server
     does is not judged and stays the server's check: a name that resolves
     to nothing, which the server refuses at step 1, and the equality operator
     of an element that names no operator class on a type whose default btree
     class is polymorphic, such as an enum, an array, a range, or a composite.
     An element on a type with no default class of its own, such as `varchar`,
     takes the class the server's `GetDefaultOpClass` picks among the default
     classes its implicit binary-coercible casts reach, the preferred type's
     first (`text_ops` for `varchar`, not `bpchar_ops`), so a `varchar` key
     under `bpchar_pattern_ops` is refused before anything is created. Once the parent's index
     exists, the server refuses a partition created or attached later whose key
     the index does not contain; a sub-partitioned partition attached between
     the check and step 1 is seen by neither and fails the run at its own step
     the same way.
3. **New partitions.** A partition created during the flow
   (`CREATE TABLE ... PARTITION OF`) gets a clone of every index on its parent,
   already attached. A table attached with `ATTACH PARTITION` ends up with an
   attached index too: the server attaches a matching index the table has, and
   otherwise builds one without `CONCURRENTLY`, which the flow cannot prevent.
   The flow therefore walks the tree again, at most five times in all, and
   refuses with `ErrPartitionedIndexUnsettled` when the last walk still found
   work.
4. **Verify.** Re-read `pg_index.indisvalid` for the parent's index. Success is
   reported only when it is valid; an index the server left invalid is an
   invariant violation, not a success.

### Derived names

A partition's index is named `<parent index name>_p<partition OID>` when that
fits in 63 bytes. Otherwise the parent name is cut at a UTF-8 character
boundary and a short digest of the full name takes its place:
`<cut name>_<8 hex digits of sha256(full name)>_p<partition OID>`. Two parent
indexes on one table that share a long prefix therefore never share a partition
index name. A name that fits is never changed, so earlier builds keep theirs.
The name is deterministic, so a rerun finds the index an earlier run built. If
the derived name is held by anything that is not a matching index on that
partition, or by an index that backs a constraint, the flow refuses rather than
choose another name.

The requested index name is the one the parser yields, already cut to 63 bytes
the way the server cuts it, so the report names the index that exists.

### Adopting an existing index

A leaf partition may already have a matching index under another name. The flow
adopts it instead of building a second copy. Attaching sets `relispartition`, so
from then on the server refuses to drop it on its own: it goes only with the
parent's index. A rerun does not undo the attach. The report marks the partition
`adopted` and names the index, so an operator sees which of their own indexes
the build took over. An index is adopted only when it is valid and ready, is
attached to no partitioned index, and backs no constraint. An index under the
derived name from an earlier run is `reused`, not `adopted`.

### Matching an existing index

An index matches the parent's when PostgreSQL would accept it in
`ATTACH PARTITION`. The flow compares each index's `pg_get_indexdef` output, read
with `search_path = pg_catalog` so every object prints schema-qualified. The key
is the uniqueness marker plus the definition from the access method on: key and
included columns, operator classes, collations, sort options, expressions,
predicate, storage parameters, and `NULLS NOT DISTINCT` (15+). The index name
and table are cut off by their exact printed form, never by searching for a
keyword, because a quoted name can contain one. A definition that does not begin
with the form the server is known to print fails closed.

A resumed parent index is matched through the server: the flow creates a probe
`ON ONLY` index from the request, in a transaction that always rolls back, under
a name no relation holds (`pgsprite_probe_<oid>`, with a numeric suffix when
taken), and compares the probe's printed definition with the existing index's.

### Debris and resume

- An invalid index under the derived name on a leaf, with no backend building
  it, is the debris of an earlier failed concurrent build. The flow removes it
  the way `RebuildAbandonedIndex` does: it proves abandonment under the table
  lock, quarantines it by OID, drops it concurrently, and builds again. The pool
  needs two connections, the concurrent build's own minimum.
- An invalid index under the derived name with a live builder refuses the run.
  The advisory lock makes that unreachable for two pg-sprite runs; it guards
  against an operator's own build.
- A recovery that renamed an abandoned index to `pgsprite_abandoned_<oid>` and
  stopped before the drop leaves the derived name free and the debris in place,
  and a concurrent build refuses a table that still carries it. The flow lists
  the quarantine entries on each leaf even when the name is free, and sweeps them
  before it builds.
- A crash between steps, and every stop but the two below, leaves a valid
  prefix: an invalid parent index and some attached partitions. Rerunning the
  same statement resumes from there.
- A partition whose attached index is invalid is not rebuilt: the parent's index
  could never become valid through it. The flow fails with an invariant
  violation naming the partition and the index.

### A unique build stopped by a partition's rows

A unique build whose partition build fails on that partition's rows (the
partition's `*InvalidIndexError` coded `data-fault`: duplicate keys, SQLSTATE
`23505`, or an index expression raising on a row) cannot keep its prefix.
PostgreSQL clones every index of a partitioned table onto a partition created
later with `PARTITION OF`, and builds one on a table attached with
`ATTACH PARTITION`, valid and unique even while the parent's index is invalid.
The parent's leftover would refuse, on every new partition, writes the schema
allows, until the rows were corrected and a rerun finished. The failed
partition's invalid index is the same hazard on that partition: a ready invalid
unique index is still maintained on every write and rejects duplicates. So the
flow unwinds before it returns, under the same table lock:

1. **The parent level, in one transaction.** It locks the partitioned table, and
   with it every partition, `ACCESS EXCLUSIVE`, each wait bounded by the pool's
   `lock_timeout` (LK-2), then proves each index it will drop under that lock:
   the parent's index, and the `ON ONLY` index of every sub-partitioned
   partition the walk was inside and had not yet attached. Each must be the
   relation the build created or resumed (the same OID, name, table, and printed
   definition the resume path matched), still a partitioned index, invalid,
   attached to nothing, and backing no constraint. Every index attached under it,
   at any depth, must carry the name the build derives for its partition: an
   index under another name was adopted from its partition, and dropping the
   parent's index would drop it with it, so the unwind refuses. It then runs a
   plain `DROP INDEX` for each, PostgreSQL's only drop for a partitioned index,
   which removes the partition indexes attached under it, and reads back that
   every proven OID is gone before it commits. A name that resolved to another
   index leaves its proven OID in place, and the transaction rolls back. Taking
   the tables' locks first, parent then partitions, means the drop never holds
   a partition's index while it waits for that partition, the order that would
   deadlock with every writer's statement. A writer's transaction that holds a
   partition and then writes through the parent can still deadlock with the
   step; the server cancels one side (SQLSTATE `40P01`), and when it is the
   step, nothing of it committed and its indexes are in `Remaining`. The drop
   builds and scans nothing, so the locks are held for catalog work alone.
2. **The failed partition's invalid index**, when the partition build proved it
   its own (`ErrBuildLeftInvalidIndex`): the debris recovery above, under the
   partition's bounded `SHARE UPDATE EXCLUSIVE` lock and the build's budget,
   then a read-back that the derived name is free. An invalid index the build
   could not prove its own is left for an operator. The recovery renames the
   index to a name derived from its OID before its `DROP INDEX CONCURRENTLY`,
   so a removal that fails is read back by that OID and `Remaining` names the
   index as it is now, with the `DROP INDEX CONCURRENTLY` that removes it; a
   rerun once the rows are corrected recovers it as debris either way. When
   the cleanup's cap ends that drop, the recovery stops the drop's backend
   before it returns, as every recovery does when its context ends
   ([invalid-index recovery](invalid-index-recovery.md#the-automatic-recovery-rebuildabandonedindex-and-dropabandonedindex)),
   so no drop of the build runs on after it.

Both steps run whatever the other's outcome. The build returns
`*PartitionedIndexUnwindError`: its `Fault` is the partition's failure, so the
outcome code stays `data-fault`, `Removed` lists what the unwind dropped, and
`Remaining` lists what is still in place, read back by OID, so a `COMMIT` whose
outcome is unknown names only what is still there. `Unwind` says why something
remains: a `*BudgetError` for a lock not granted in time,
`ErrPartitionedIndexUnwindUnproven` for an index the unwind could not prove its
own, or the step's own error. With nothing remaining, a rerun once the rows are
corrected creates the parent's index again and builds every partition from the
beginning; with something remaining, the rerun resumes from it as from any
prefix, and stops and unwinds again if the rows still break the index. A build
that is not unique keeps its prefix on every stop. The verdict carries the
outcome in `partitioned_index_fault` (`unwound`, `remaining`).

The unwind runs after the flow returns, still under the table lock, on the
cleanup context described below, so a caller's cancel that lands while it
drops does not cut it short and leave the parent's unique index in place. The
data fault outranks that cancel: the outcome is still `data-fault`. Without a
cancel the unwind keeps the bounds its own statements carry. The online
attach, which runs the build as one step under its own lock, unwinds the
same way ([in an online attach](#in-an-online-attach)).

### A stopped unique build

A build stopped mid-build stays resumable, so the leaf partitions' indexes stay
for the rerun: a leaf whose build the stop interrupted holds an invalid index
under the derived name, which the rerun recovers as debris. Two stops count:
the caller's, whose context is cancelled or passes its deadline, and a
partition's concurrent build cancelled from outside while the caller still
waits (`progress.Tracker.CancelBuild`, or an operator's `pg_cancel_backend`).
A unique build's `ON ONLY` indexes are different from the leaves'. They build
nothing a rerun needs, and while one stands invalid PostgreSQL still clones it,
valid and unique, onto every partition created or attached later, the hazard
the data-fault unwind exists for. So after either stop a unique build removes
each of **its own** `ON ONLY` indexes that **no partition index is attached
to**: the parent's, whether this run created it or resumed one an earlier run
created, and each sub-partitioned partition's the walk was inside and had not
attached. This section is the full statement of that cleanup; the other
documents that mention it link here.

- **Proof and drop are the data-fault unwind's.** One transaction locks the
  tree `ACCESS EXCLUSIVE`, each wait bounded by `lock_timeout` (LK-2), proves
  each index by OID (name, table, definition, a partitioned index, invalid,
  attached to nothing, backing no constraint), drops it, and reads back that
  its OID is gone; what is gone is then read back by OID outside the
  transaction. A root with any index attached under it is **kept**, since
  dropping it would drop partition indexes the rerun resumes from, and the
  other roots are still dropped. A leaf's index and an index the proof refuses
  are never dropped. An index whose creating `COMMIT` returned an unknown
  outcome is proven like any other; one the catalog no longer holds is left
  out, since a create that never committed made nothing.
- **The table lock is proven inside the drop's transaction.** The table's
  advisory lock is held on a dedicated session dialed from the
  `dbconn.Config`, not on a pool session, so neither stop reaches it:
  `Tracker.CancelBuild` signals only the backend of the concurrent build it is
  tracking, and `pg_cancel_backend` cancels a statement without ending its
  connection. The keepalive that watches the lock reports a loss only some
  time after it, though, so the transaction first proves, under the tree's
  lock, that the advisory lock is held in the pool's database by the lock's
  own session, matched by PID and backend start (LK-1), the check the build
  runs before its first step. A lock the keepalive has already reported lost
  runs no transaction. Either way nothing is dropped, every root is named in
  `Remaining` with its `DROP INDEX`, and a lost lock makes the outcome
  `invariant-violation` as it always does, with the leftovers typed on
  `*PartitionedIndexLockLostError` ([locks and budgets](#locks-and-budgets)).
  The data-fault unwind runs the same check.
- **Kept is a trade, and the cost of undoing it is named.** A stop after the
  first partition's index is attached keeps the parent's index, so on a table
  with many partitions it usually is kept: hours of built partition indexes are
  worth more than removing the hazard at once, and the rerun ends it. Until
  then every partition created under the table gets a valid copy of it. The
  error and the verdict name the `DROP INDEX` that backs out instead, and say
  that it drops every partition index attached under the parent's with it.
  A stop that lands after the last attach, in the build's final reads, finds
  the parent's index valid: the build finished, so it is kept the same way
  and nothing is named as remaining, and the rerun only confirms it.
- **Bounded.** The cleanup runs on a context detached from the caller's
  cancellation (`context.WithoutCancel`) and ended if the table lock is lost.
  It is capped at `sessionCleanupTimeout` (5 s) for the whole cleanup however
  many partitions there are: after a caller's stop, counted from the later of
  the stop and the cleanup's start, and after a stop from outside, from the
  cleanup's start, since nothing else would end it while the caller waits. The cap is longer than
  `dbconn.DefaultLockTimeout`, so under the default budgets one drop can wait
  out its whole `lock_timeout` and still be reported. A build its caller stops
  therefore returns at most 2 × `sessionCleanupTimeout` (10 s) later than it
  did before: the cap, then one detached step bounded by
  `sessionCleanupTimeout` for what the cap interrupted. That step is the
  rollback of the transaction the cap ended, or, when the cap ended the
  data-fault unwind's `DROP INDEX CONCURRENTLY` of the failed partition's invalid
  index, the recovery's cancel of that drop's backend, its wait until the
  backend stopped, and its read-back of the index by OID, on the recovery's
  own session outside any transaction; when the removal failed some other
  way, the build's own read-back of the index by OID takes that place.
  The second runs only when the cap ended the removal itself; a cap spent
  before the removal began leaves the index under the name it was built
  with, and nothing to read back. A build cancelled from outside returns at
  most as long after its cancelled statement did. A build that lost its
  table lock adds up to two
  more `sessionCleanupTimeout` waits after the cleanup: the release of the
  lost lock's session, then the read-back that names what the build left.
  Either way it takes the tree's `ACCESS EXCLUSIVE` lock for its transaction,
  queued behind the table's readers and holding back new queries for up to
  `lock_timeout`; there is no stop without it, since a stop without it would
  leave the hazard in place.
- **Reported, never masking the stop.** The build returns
  `*PartitionedIndexCancelError`. It matches the step's error and, after a
  caller's stop, the caller's cause (`context.Canceled`,
  `context.DeadlineExceeded`, or the caller's own), coded
  `cancelled-by-caller`; after a stop from outside its `Cause` is nil and it is
  coded `cancelled-externally`. An invariant violation or an unknown `COMMIT`
  keeps its own code. `Removed` lists what the cleanup dropped, `Kept` what it
  left because partition indexes are attached under it, and `Remaining` what
  it could not prove, lock, or reach within the cap, each named in the error
  with the `DROP INDEX` that removes it; `Unwind` says why an index remains,
  and it is not unwrapped, so a spent cap never reads as the caller's
  deadline. `migrate.Run`'s failed verdict carries the same three lists in
  `partitioned_index_cancel`. Every such stop of a partitioned build is wrapped
  this way, unique or not.
- **Unique only.** A build that is not unique drops nothing after a stop: its
  invalid parent index enforces nothing on the partitions created later, and
  the drop would take the tree's `ACCESS EXCLUSIVE` lock for no safety gain.
- **Resume.** With the parent's index removed, the rerun creates it again,
  recovers the stopped leaf's debris, and builds every partition; with it kept,
  the rerun resumes from it.

#### In an online attach

The online attach (`executor.AttachPartitionOnline`) gives a table to attach
that is itself partitioned a parent's index that backs no constraint through
this build, run as one step on the table under the attach's own advisory lock
on the parent. Until the attach, the table is a standalone partitioned table,
so its invalid `ON ONLY` unique index is cloned onto every partition created
under it, the same hazard. The attach therefore runs the build's own cleanup
after its own body stops, on the same capped cleanup context: the data-fault
unwind after a partition's rows break the index, and the cleanup above after a
stop by the caller or from outside, with the same proof, scope, and cap. Two
things differ:

- **The lock proven is the attach's.** The drop's transaction proves the
  advisory lock of the parent the attach locked, held by the attach's lock
  session, rather than a lock on the table itself; a lock lost makes the
  attach drop nothing and return the same `*PartitionedIndexLockLostError`,
  naming the table's `ON ONLY` index and the failed leaf's index.
- **Only the index step is touched.** The cleanup runs only when the step
  that stopped the attach was this build. What earlier steps gave the table
  (the bound proof, the parent's `CHECK`s and `NOT NULL`s, indexes already
  built) stays, as it does for every other stop of the attach, and the index
  step runs before the `DEFAULT` partition's proof is added, so there is none
  to drop. The table is not attached, so nothing half-attached remains. The
  rerun takes what earlier steps left, creates the table's `ON ONLY` index
  again, recovers the stopped leaf's debris, and attaches.

`migrate.Run`'s failed verdict for the attach carries the same fields as the
build's: `partitioned_index_cancel` after a stop by the caller or from outside,
and `partitioned_index_lock_lost` after a lost lock.

The attach's own stop handling, its `DEFAULT` partition proof withdrawal,
runs first, inside its body. The cleanup then adds at most
2 × `sessionCleanupTimeout` (10 s) beyond what the attach took to return
before.

### Rolling back an unfinished build

A run that is killed or crashes leaves the parent's `ON ONLY` index invalid, and
PostgreSQL clones every index of a partitioned table, valid or not, onto a
partition created or attached later, as a valid index. A leftover unique index
therefore rejects, on every new partition, writes that a schema without the
index allows. An operator who rolls the desired file back to drop the index
must be able to remove it, so a desired-state plan drops a partitioned parent's
invalid index the file no longer declares, as the execution
`unfinished-partitioned-index-drop` (`executor.DropUnfinishedPartitionedIndex`),
without `--accept-blocking`. This section is the full statement of that drop;
the other documents that mention it link here. It drops nothing until it has
proven no build of the index is still running:

1. It takes the table's advisory lock without waiting, the same lock the flow
   holds for its whole run. A flow between two partitions holds no table lock at
   all, so this is the only proof one is not running; a lock another session
   holds stops the drop with `table-lock-held` (`*dbconn.TableLockHeldError`)
   and nothing dropped. The lock session is dialed from the `dbconn.Config`
   (`Options.Connection` for a library caller of `RunDesired`) and confirmed in
   the pool's database as the flow's is.
2. Under that lock it reads `pg_stat_progress_create_index` for an index build
   on the table or any partition in its tree, such as one an operator started by
   hand, and stops with `invalid-index-build-in-flight` and nothing dropped when
   it finds one. It reads the view before it requests the table's lock so that
   the drop does not queue behind a build it can see and block the tree's
   writes for its `lock_timeout`.
3. In one engine-owned transaction under the run's brief `lock_timeout` and
   `statement_timeout` (`--lock-timeout` and `--statement-timeout`) it locks
   the table `ACCESS EXCLUSIVE`, which reaches every partition; a lock not
   granted within the budget is a refusal with cause `lock-budget` and nothing
   dropped. Every index build holds its table's `SHARE UPDATE EXCLUSIVE`
   or stronger until it ends, so once granted the lock also waits out a build the
   view hid from this role, and an attach,
   which takes `ACCESS SHARE` on the
   parent and the partition, cannot turn the index valid under it. A build run
   by hand, statement by statement, holds no lock and shows no progress between
   two of its statements, so it is not excluded: the advisory lock, which every
   pg-sprite build holds for its whole run, is the only guard for a build
   between steps, and a hand-run build's next attach fails once the drop
   commits, with nothing else lost (LK-5). It reads the
   index again: still the parent's partitioned index, not attached under another,
   with the plan's definition, and, by that OID, still invalid; anything else is
   `dropped-index-drift`, nothing dropped. A replica identity index in the
   tree, the parent's or a partition's attached under it, is refused as
   `unsupported-statement` (class `capability-boundary`), nothing dropped: the
   planner refuses such a drop with `replica-identity` at plan time, and this
   read catches an identity set after the plan. The plain `DROP INDEX` (never
   `CONCURRENTLY`, which PostgreSQL rejects for a partitioned index) then removes
   the parent's index and every partition index attached under it, and the
   transaction reads back that none is left before it commits.

The drop changes only the catalog, so once granted the lock is held only for
that change and the read-back. That is why it runs as an ordinary step of a reviewed plan rather than
as an accepted blocking statement: it is the same brief, bounded
`ACCESS EXCLUSIVE` window the partitioned key build's parent step takes, and
its commit ends `executed`, exit 0, with `blocking_passthrough` false. It is
still destructive and needs `--expect-fingerprint` and `--allow-destructive`:
the partition indexes attached under the leftover go with it, including an
index the flow adopted from a partition, which existed before the build and
answered that partition's lookups. A partition index the killed run had built
but not yet attached, valid or invalid, and invalid debris under a derived name, are not attached
to the leftover; they stay on their partitions for the
[runbook](invalid-index-recovery.md#an-unfinished-partitioned-index-build).
A consumer that runs plan statements itself must hand this one back to
pg-sprite: the statement as written skips the proof that no build is still
running. A valid partitioned index the file removes keeps the `blocking-index-drop`
path, and so does an invalid one the file redefines under the same name.

The imperative front door takes the same drop for the statement an operator
reaches for: `migrate --alter "DROP INDEX name"`, plain and without `CASCADE`,
naming a partitioned table's invalid index. `migrate.GateWithCatalog` reads the
index's validity with its kind and lets that one statement through, and `Run`
admits it as it admits an accepted blocking drop — the table resolved from the
index, a stopped copy-and-swap run on it refusing the drop, and
`destructive-change` without `--allow-destructive SCHEMA.TABLE` naming it — but
asks for no `--accept-blocking`. It reads the index's definition from the live
catalog under the search path a plan's introspection uses and hands it to the
same `executor.DropUnfinishedPartitionedIndex`, so the proof and every stop
above are the desired-state drop's, and so is the verdict. `migrate --alter
--dry-run` asks the same admission (`migrate.PlanUnfinishedPartitionedIndexDrop`)
and reports its refusal or the alter-source plan with the drop's one step and
the execution `unfinished-partitioned-index-drop`; what the executor proves
under the table's lock is read only when the drop runs. `DROP INDEX
CONCURRENTLY` of the leftover stays refused, naming the plain drop, and a valid
partitioned index keeps the accepted blocking drop.

### A tree that changes during a run

The tree is listed at the start of each pass, and a build can take long. Every
statement names its relation and the server resolves the name when it runs, so
each step proves identity first and refuses with an invariant violation naming
ST-7 when a name moved:

- **Leaf build.** The flow proves the partition's OID still has the listed
  schema and name and is still a direct child of the same parent. The concurrent
  build repeats the check on its own session, after it resolves the table name.
  A concurrent build cannot run in a transaction, so one that lands on a
  replacement table is found afterwards, from the index's own `indrelid`, and
  the flow refuses. Nothing is dropped, because the flow cannot prove that index
  is the one it created: the error names the index and the table it is on for an
  operator to inspect.
- **`ON ONLY` statements** (the parent's, a sub-partitioned partition's, and the
  probe's). One transaction locks the table by name under the bounded
  `lock_timeout`, proves it is still the partitioned table with the expected OID,
  runs the statement, and reads the index it created: it must be a partitioned
  index on that OID, or the transaction rolls back. The parent's index is also
  read again by name before the flow relies on it, and its OID and printed
  definition must be the ones created or checked, so an index dropped and
  recreated under its name refuses the run.
- **Attach.** One transaction locks the partition in `SHARE UPDATE EXCLUSIVE`
  mode, which a detach cannot take until the transaction ends and which does not
  block the partition's writers, then proves the partition, the parent's index,
  and the partition's index by OID, runs the attach, and reads `pg_inherits`
  again: the partition's index must be attached to the parent's index by OID, or
  the transaction rolls back. A partition detached after its index was built is
  refused with ST-7. The error gives the last-known names and OIDs of the index
  and the partition and asks an operator to inspect the catalog, because a name
  captured earlier may no longer name the same relation. The index stays: the
  flow drops nothing it did not just prove abandoned, and a rerun does not list a
  table that left the tree.

### Locks and budgets

- Every statement except the concurrent builds runs in its own short
  transaction under the pool's bounded `lock_timeout` and `statement_timeout`
  (LK-2); a session where either is 0 is refused. `ALTER INDEX ... ATTACH
  PARTITION` takes `ShareUpdateExclusiveLock` on the parent's index,
  `AccessShareLock` on the parent and the partition, and `AccessExclusiveLock` on
  the partition's index until its transaction commits. A statement opens the
  indexes of the table it reads or writes and releases them when it ends, so the
  attach waits behind DML statements running on that partition (not behind a
  writer's open transaction), and while it holds or waits for the index, every
  new statement on that partition that opens it queues behind. The step's
  `lock_timeout` bounds the attach's wait to acquire the lock: a wait that runs
  out is `budget-lock-exceeded`, the finished partitions stay attached, and a
  retry resumes. Once acquired, the lock is held through the read-back and the
  commit, each statement bounded by `statement_timeout`, and statements queued
  behind it wait under their own clients' timeouts. Other partitions are never
  affected, and the transaction is brief.
- Before the attach, the step locks the partition `SHARE UPDATE EXCLUSIVE`, so
  that the proof that it is still in the tree holds until commit. That lock does
  not conflict with DML, but it waits behind anything that holds
  `SHARE UPDATE EXCLUSIVE` or a stronger lock on the partition: `VACUUM`,
  `ANALYZE`, `CREATE INDEX [CONCURRENTLY]`, and `REINDEX CONCURRENTLY`. An autovacuum normally gives way to the lock request,
  but an anti-wraparound autovacuum does not, so on a large partition it can make
  every attach `budget-lock-exceeded` until it finishes; the finished partitions
  stay attached, and a retry resumes.
- The step locks the partition before the attach takes `ACCESS SHARE` on the
  parent, which is the opposite order from a plain `DETACH PARTITION` (the
  parent `ACCESS EXCLUSIVE` first, then the partition). When the two overlap, the
  server either lets the step's `lock_timeout` run out (`budget-lock-exceeded`)
  or detects a deadlock and cancels one side with SQLSTATE 40P01. When the step
  is the side cancelled, the outcome is `execution-failed`: nothing of that step
  committed, and a rerun resumes from the partitions already attached. The leaf builds, being
  concurrent, do not block writers.
- Statements derived from the parent's definition are fully schema-qualified, so
  they read the same under any `search_path`. The statements that carry the
  request's own text (`ON ONLY` and the probe) run with the target's schema,
  then `public`, on the path, the same path a concurrent build pins.
- The table lock is taken on a session of its own, dialed from the
  `dbconn.Config`, and every step runs on the pool. Before the first step the
  flow asks the pool's database which backend holds the lock, and refuses with
  LK-1 unless it is the lock session's backend, matched by PID and backend
  start, so a config and a pool that point at different databases or servers
  are caught before anything is created. When the pool's role cannot see that
  session's backend start, which `pg_stat_activity` hides from another role
  without `pg_read_all_stats`, the flow refuses with `ErrTableLockUnconfirmed`
  instead. A lock session that cannot read its own backend start, because the
  `dbconn.Config` logs in as one role and runs as another, is refused earlier,
  before the lock is taken, with `dbconn.ErrSessionStartHidden`; both carry
  the `table-lock-unconfirmed` code.
- A lock that is lost voids the run: the flow's context ends with it, and the
  error joins `ErrInvariantViolation` and `dbconn.ErrTableLockLost` (LK-1),
  whatever the interrupted step reported, so a lost lock is never a retryable
  `invalid-index-*` outcome. Without the lock the build drops nothing: no
  data-fault unwind, no cleanup after a cancel. The error is a
  `*PartitionedIndexLockLostError`: its `Leftovers` name each of the build's
  indexes that is still in place and invalid, read back by identity on a
  transaction that always rolls back, capped at `sessionCleanupTimeout` — the parent's
  `ON ONLY` index, created or resumed, each unattached sub-partitioned partition's, and the
  failed partition build's own invalid index — each a
  `PartitionedIndexLeftover` whose `Drop` is the statement that removes it
  (`DROP INDEX` for an `ON ONLY` index, `DROP INDEX CONCURRENTLY` for a
  leaf's). `Step` keeps the interrupted step's error, outside the error
  chain, so its own type and code never route an outcome the lost lock
  voids; `ReadBack` says when the read failed and every candidate is listed
  instead.
- A step's transaction rolls back through `rollbackBounded`, the one bound on
  an executor transaction's rollback after a stop: on a context detached from
  the stop and capped at `sessionCleanupTimeout`, so a cancelled run leaves no
  transaction open on a pooled connection. A rollback the cap ends closes its
  connection, and the pool destroys it rather than reuse it.
- Catalog reads are `pg_catalog`-qualified (CO-9). Generated SQL quotes every
  identifier with `pgx.Identifier{...}.Sanitize()`.

### Building the statements

The parent and partition statements come from the request through
`pkg/statement`, the parse boundary: `statement.OnlyIndex(sql)` returns the
request as `CREATE INDEX ... ON ONLY` without `CONCURRENTLY`, and
`statement.PartitionIndex(parentIndexDef, schema, table, name, form)` takes the
parent index's `pg_get_indexdef` and returns
`CREATE INDEX CONCURRENTLY name ON schema.table ...` (`PartitionIndexConcurrently`,
a leaf) or `CREATE INDEX name ON ONLY schema.table ...` (`PartitionIndexOnly`, a
sub-partitioned partition and the probe). They set the name, the target relation,
and the `ONLY` and `CONCURRENTLY` flags, and change no column, expression, or
predicate.

## Where it plugs in

- **Executor (core).** `executor.BuildPartitionedIndex(ctx, cfg, pool, pt, sql,
  budget)` runs the flow as a library call, and
  `BuildPartitionedIndexWithProgress` adds a progress tracker. `cfg` is the
  `dbconn.Config` the pool was made from, because the advisory lock opens a
  dedicated session the pool cannot supply. It is admitted only for a
  partitioned target (ST-7). Its refusals are typed: `ErrNotPartitionedTable`,
  `ErrPartitionedIndexNameTaken`, `ErrForeignTablePartition`,
  `ErrUniqueIndexPartitionKey`, `ErrTableLockUnconfirmed`, `ErrPartitionDetachPending`,
  `ErrPartitionedIndexTablespace`, and `ErrPartitionedIndexUnsettled`, beside the
  concurrent build's own. The report lists each partition the run gave an index
  (`built`, `reused`, `adopted`, or `partitioned`) and whether it recovered
  debris.
- **Progress.** Step one is the parent's index and each partition that needs
  work is one step after it. `total_steps` starts at the partitions found plus
  one and grows when the flow finds more (`Tracker.AddSteps`). It is an upper
  bound, not a forecast: whether a partition needs work is read from the catalog
  when the flow reaches it, so a partition that already has its index attached
  takes no step and a resumed run finishes below the total. A step never goes
  back: a sub-partitioned partition's own attach stays on the step of the last
  partition below it.
- **Preflight, planner, migrate, plan report.** A `CREATE INDEX` on a partitioned
  parent routes to the flow instead of being refused, as a new execution kind
  that names it. The blocking substitute stays refused, and so do index adoption
  and the pre-18 `NOT VALID` foreign key. Partitions are listed at execution time,
  not baked into the plan, because they can change between plan and apply.
- **Diff.** An invalid partitioned index on the live parent whose definition
  matches the desired one plans as an unfinished build (the same `CREATE INDEX`),
  so a desired run that crashed mid-flow resumes instead of re-planning empty.
  One the desired file no longer declares plans as its proven drop
  ([Rolling back an unfinished build](#rolling-back-an-unfinished-build)).

## Primary key and unique constraints

`executor.AddPartitionedKey(ctx, cfg, pool, pt, sql, budget)` (and
`AddPartitionedKeyAsStep`) adds a `PRIMARY KEY` or `UNIQUE` constraint to a
partitioned table online. `migrate --alter` (`migrate.Run`) routes a lone
`ADD PRIMARY KEY` or `ADD UNIQUE` on a partitioned table to it, on the submitted
statement (`preflight.RoutesToPartitionedKeyBuild`), before the plain table's
`USING INDEX` sequence the planner makes for it meets the partitioned-parent
refusal; a forced run and `ADD CONSTRAINT ... USING INDEX` still meet that
refusal. The dry run plans it with the execution `partitioned-key-build` and
reports the shape and partition key refusals; the
parent's checks are read only under the build's lock, so for those the dry run
reports the build and the apply refuses. Desired-state plans (`diff`,
`migrate --desired`) route the key a file adds too
([below](#routing-from-a-desired-file)). A plain
`ALTER TABLE parent ADD CONSTRAINT` builds every partition's index under
`ACCESS EXCLUSIVE`, but it adopts a partition's unattached constraint of the
same definition instead of building one. The flow relies on that:

1. **Admission**, before the lock: exactly one schema-qualified
   `ALTER TABLE parent ADD CONSTRAINT name {PRIMARY KEY | UNIQUE} (columns)`.
   The name is required, because each partition's index and constraint are named
   `<name>_p<partition OID>` (the derived names above) and a rerun finds them by
   those names. `INCLUDE`, `NULLS NOT DISTINCT`, `DEFERRABLE`, `INITIALLY
   DEFERRED`, `WITH (...)`, `USING INDEX TABLESPACE`, `USING INDEX`, `ONLY`, and
   a repeated column are refused (`partitioned-key-unsupported-shape`); a dry run
   calls `AdmitPartitionedKeyShape` for the same answer.
2. **Under the advisory table lock**, before any partition is touched: the
   target must be partitioned; the key must include every partition key column
   (the unique index check above, with its error; a constraint's key takes each
   column's own collation and its type's default operator class, so a partition
   key under another collation or equality operator is refused there too, where the
   parent's `ADD CONSTRAINT` would fail only after every partition's key was
   built); the parent must not already
   have another constraint under the name, a relation holding the name its index
   would take, or, for a primary key, another primary key
   (`partitioned-key-parent-conflict`); a primary key's columns must be
   `NOT NULL` on the parent. A parent that already has exactly the requested
   constraint, adopted on every partition, is reported done: that is what a run
   that stopped after its last commit leaves.
3. **The tree** may hold partitioned partitions at any depth, but not a
   foreign table (`foreign-table-partition`), which cannot carry the key's
   index, nor a partition whose
   `DETACH PARTITION ... CONCURRENTLY` has not finished
   (`partition-detach-pending`): it is leaving the tree, so a key given to it
   would not stay the parent's.
4. **Each leaf** gets its unique index built concurrently and then
   `ADD CONSTRAINT ... USING INDEX` in a brief transaction (`ensureLeafKey`),
   resumed from whatever the leaf holds. A partitioned partition that already
   has the requested key, attached to nothing, is reported `found`, and the
   partitions under it need no step: its constraint already adopted theirs.
   One with a conflicting key constraint, or a relation under the name its
   constraint would take, is refused before any leaf is touched.
5. **Each partitioned partition**, deepest first, takes the parent's step
   below for the partitions directly under it, under its own derived name
   `<name>_p<partition OID>`, and is reported `adopted`. On PostgreSQL 14 to 17
   its `ADD CONSTRAINT` alone would take `ACCESS EXCLUSIVE` on the partition
   and `SHARE` on the partitions under it; the step's `LOCK TABLE` takes
   `ACCESS EXCLUSIVE` on all of them, as the parent's does, so the proof holds
   until the statement runs, and it reads back only the catalog changes. A
   leaf's or a partitioned partition's step first locks each partitioned
   partition above it with the lock that excludes a detach and proves it still
   under its listed parent, so a partition detached from the target since the
   listing refuses the step before it changes anything. A partitioned
   partition's existing unique index of the key's columns that backs no
   constraint is not reused: its leaves' indexes are attached to it, so each
   leaf gets a second index built and the old partitioned index is left in
   place, since PostgreSQL cannot turn a partitioned index into a constraint. Drop
   it first to avoid the duplicate storage.
6. **The parent's step**, one brief transaction under `lock_timeout` and
   `statement_timeout`:

   ```sql
   LOCK TABLE schema.parent IN ACCESS EXCLUSIVE MODE;
   -- prove the name is still the resolved table; list the tree; every partition
   -- directly under it must have exactly one unattached constraint of the key,
   -- the one its step recorded on the recorded index
   ALTER TABLE schema.parent ADD CONSTRAINT name PRIMARY KEY (columns);
   -- read back: the parent's constraint and its valid partitioned index, and on
   -- every direct partition the adopted constraint (conparentid) is the
   -- recorded one, on
   -- the recorded index OID, now attached to the parent's index
   COMMIT;
   ```

   The `LOCK TABLE` takes the locks the `ADD CONSTRAINT` takes, so the proof
   holds until the statement runs. A partition no step covered (a partition
   created meanwhile) would have its index built under the lock, so the step
   adds nothing and the walk goes round again, up to five passes
   (`partitioned-key-unsettled`). Any other mismatch, before or after the
   statement, is an invariant violation and the transaction rolls back. The
   window holds `ACCESS EXCLUSIVE` on the tree for catalog reads and writes only,
   and the proof and the read-back each read every partition in a fixed number of
   statements (the partitions' OIDs passed as one array), so the number of
   statements, and of round trips, under the lock does not grow with the number
   of partitions; the lock itself and each read still cover every partition
   (`TestAddPartitionedKeyParentStepRoundTrips`).

The report (`PartitionedKeyReport`) lists each leaf's constraint, index, and
action (`found`, `constrained`, `built`, or, for a partitioned partition,
`adopted`, and whether it recovered debris), the
parent constraint's OID, the passes, and the duration.

### Routing from a desired file

A desired file that declares a primary key or unique constraint the live
partitioned table lacks plans an `add-constraint` statement, schema-qualified
and named: the diff fills in the server's default name
(`<table>_<columns>_key`, `<table>_pkey`) for an unnamed constraint. The planner
gives it a plain table's steps, a concurrent unique build and
`ADD CONSTRAINT ... USING INDEX`, which cannot run on a partitioned parent.
`diffplan.Plan` calls `plan.RouteDesiredPartitionedKeyBuilds` on a partitioned
target before `plan.RoutePartitionedParent`, and it replaces those steps with
the statement itself and the execution `partitioned-key-build`, the same
contract `migrate --alter` plans. `RoutePartitionedParent` leaves the routed
statement alone.

A desired-state plan runs no admission of its own between `diff` and the run,
so the router routes only a statement `executor.AdmitPartitionedKeyShape`
accepts: a plan that shows the build is one the run executes as the build. A
key with a clause the build cannot carry (`INCLUDE`, `NULLS NOT DISTINCT`,
`DEFERRABLE`, `WITH (...)`, `USING INDEX TABLESPACE`) keeps the planner's steps
and meets the partitioned-parent refusal. The imperative router routes every
key, because its dry run then runs the build's admission and refuses with the
build's own reason.

`migrate --desired` (`migrate.RunDesired`) runs each statement through
`migrate.Run`, which routes the key to the build on the statement, with the
same verdicts as `migrate --alter`. Its plan admission checks
`Options.Connection` before the first statement, as it does for the
partitioned index build. `diff --sql` prints the statement commented out,
since run as written it builds every partition's index under
`ACCESS EXCLUSIVE`.

The diff never plans `ADD CONSTRAINT ... USING INDEX` on a partitioned parent,
which PostgreSQL refuses. A live index on the parent under the key's name is
dropped and the key built fresh: the build refuses a parent that already holds
a relation under the name, and the drop is the plain, blocking
`blocking-index-drop`, which runs only under `--accept-blocking`. A partition's
own valid unique index of the key's definition, attached to nothing, is outside
the desired file, which models only the parent, and the build gives it the
constraint instead of building another (`constrained`).

A primary key over a column the live table allows to be `NULL` is planned after
the `SET NOT NULL` the file's key implies, so it reaches the build with the
column already `NOT NULL`. Duplicate rows fail a partition's unique build with
`data-fault`; the returned error names the partition and its invalid index, but
the failed verdict does not yet, and once the rows are fixed the next run
resumes from the partitions already constrained. Unlike the index build, the key
build has nothing to unwind for partitions created later: it creates nothing on
the parent until its last step, the parent's `ADD CONSTRAINT`, so a stop on a
partition's rows leaves no parent index or constraint for PostgreSQL to copy onto
a new partition. The constraints already on other partitions are their own and
are not inherited, and the failed partition keeps its invalid unique index, which
refuses duplicate writes on that partition alone, until the rerun removes it.

## Out of scope

- A changed index on a parent, which plans as a drop and a recreate. The drop
  needs a reviewed drop from a schema file (M2.2) and stays refused.
- Primary key and unique constraints added with `ADD CONSTRAINT ... USING INDEX`
  on a parent. PostgreSQL does not support them (`parent-index-adoption`);
  `AddPartitionedKey` above builds the plain form instead.

## Verified against PostgreSQL

Checked on PostgreSQL 14, 16, and 18, in `psql` and by the integration tests in
`pkg/executor`:

- `CREATE INDEX ... ON ONLY` on a partitioned table creates an invalid index and
  holds `ShareLock` on the parent. On a table with no partitions it is valid at
  once.
- `ALTER INDEX ... ATTACH PARTITION` holds the lock modes listed above, the same
  on every major (`TestAttachPartitionLocksThePartitionsIndex`, read from
  `pg_locks`). The parent's index becomes valid with the last partition's attach.
- A partition created with `PARTITION OF` after the parent's `ON ONLY` index
  exists gets an index already attached, even while the parent's index is still
  invalid. A table added with `ATTACH PARTITION` gets its matching index attached
  or a new one built.
- A sub-partitioned partition's `ON ONLY` index can be attached to the parent's
  index before its own partitions have theirs; both turn valid once the lowest
  level is covered.
- A foreign table partition leaves the parent's index invalid for good.
- Another backend's build under the derived name is an invalid index with a
  `pg_stat_progress_create_index` row, and the flow refuses it with that backend's
  process ID. A concurrent unique build that fails on duplicate rows leaves its
  index invalid; a pg-sprite run removes it before it returns
  (`TestBuildPartitionedIndexRemovesAUniqueBuildStoppedByDuplicateRows`), and a
  run that crashed first leaves it for the next run to remove
  (`TestBuildPartitionedIndexRecoversDebrisOfAFailedBuild`).
- The parent's invalid `ON ONLY` unique index is cloned onto a partition created
  afterwards with `PARTITION OF` as a valid unique index, which then refuses a
  duplicate key there; with the parent's index dropped, the new partition takes
  the duplicate.
- Writers are not blocked during the leaf builds and are held back only briefly
  by each attach: a writer under a one-second `lock_timeout` keeps committing for
  the whole run.
