# Adding a foreign key to a partitioned table online

On PostgreSQL 14 to 17, `ALTER TABLE parent ADD FOREIGN KEY ... NOT VALID` is refused for a
partitioned table ("cannot add NOT VALID foreign key on partitioned table"). The only native
form validates every partition while it holds `SHARE ROW EXCLUSIVE` on the whole tree, which
blocks every writer for the whole scan.

The same plain statement adopts a partition's existing foreign key of the same definition
instead of creating and validating one. `executor.AddPartitionedForeignKey` builds on that:

1. For each leaf partition, `ADD CONSTRAINT <derived> FOREIGN KEY ... NOT VALID` in a brief
   transaction, then `VALIDATE CONSTRAINT`, which scans under `SHARE UPDATE EXCLUSIVE` while
   writes continue.
2. On the parent, in one brief transaction: lock the tree and the referenced table, prove every
   leaf has exactly one validated, unattached foreign key of the definition (the one step 1
   recorded), run the plain `ADD CONSTRAINT <name> FOREIGN KEY ...`, and read back that every
   leaf's foreign key now has `conparentid` set to the parent's under its recorded OID. Any other
   outcome rolls the transaction back. The proof and the read-back each read every leaf in a
   fixed number of statements (the leaves' OIDs passed as one array), so the number of
   statements, and of round trips, under the locks does not grow with the number of partitions;
   the locks themselves and each read still cover every partition
   (`TestAddPartitionedForeignKeyParentStepRoundTrips`).

Every statement the build runs is rendered from the requested foreign key. A foreign key with no
referenced column list (`REFERENCES app.accounts`) references the referenced table's primary key,
as the server's own statement does, so the build reads the primary key's columns, in key order,
in the read that resolves the referenced table under its lock, and checks every step against
them. Its statements still name no referenced columns, so the server takes the primary key's own
index for every leaf and the parent, as for the statement the operator wrote: a column list would
let it take any immediate unique index on those columns, an older one first
(`TestAddPartitionedForeignKeyReferencingThePrimaryKey`). A referenced table with no primary key,
a deferrable one, or one whose primary key has another number of columns is refused there with
`partitioned-foreign-key-unsupported-shape`, before any leaf step, as the server refuses each;
the dry run's catalog admission reads the same.

The derived leaf name is the parent constraint's name, `_p`, and the leaf's OID, cut with a digest
when it would pass the identifier limit (the partitioned index build's derivation). A rerun reads
each leaf and resumes: a validated matching foreign key under any name is reused, a `NOT VALID`
one is validated, and nothing is added twice.

## Sub-partitioned partitions

A partitioned table's plain `ADD FOREIGN KEY` adopts a matching, validated, unattached foreign key
on a sub-partitioned partition the same way it adopts a leaf's, and the sub-partitioned
partition's own `ADD FOREIGN KEY` adopts its partitions'. So a tree with sub-partitioned
partitions at any depth runs bottom up: step 1 runs on every leaf, then step 2 runs on each
sub-partitioned partition, deepest first, for the partitions directly under it, under the
partition's derived name, and finally on the parent. Each of those steps proves and reads back
only the partitions directly under its table; a sub-partitioned partition's foreign key already
adopted the ones below. Its `LOCK TABLE` takes `SHARE ROW EXCLUSIVE` on the partition and every
partition under it, and its `ADD FOREIGN KEY` takes the referenced table's `ACCESS EXCLUSIVE` for
the brief transaction, as the parent's does, so the referenced table's brief `ACCESS EXCLUSIVE`
window, each one queued behind that table's open readers for up to the lock budget, happens once
per sub-partitioned partition and once more for the parent; a deadlock there is
`partitioned-foreign-key-deadlocked` too. The report lists such a partition with the action
`adopted`. On a rerun, a sub-partitioned partition that already has the validated foreign key,
attached to nothing, is `found`, and the partitions under it need no step. Checked in `psql` on
PostgreSQL 14 and 17: the leaves' foreign key OIDs are unchanged through both adoptions, and the
chain `conparentid` runs leaf → sub-partitioned partition → parent
(`TestAddPartitionedForeignKeyThroughSubPartitionedPartitions`).

## A deadlock in a step

The parent's step takes the tree's `SHARE ROW EXCLUSIVE` first, then the referenced table's
`SHARE ROW EXCLUSIVE`, and its `ADD FOREIGN KEY` then asks for the referenced table's
`ACCESS EXCLUSIVE`, the order the server's own statement takes them. A transaction that holds a
lock on the referenced table and then writes the partitioned table takes them the other way
round: the step waits for it on the referenced table, it waits behind the tree's lock, and the
server breaks the cycle. A writer of the referenced table holds `ROW EXCLUSIVE`, which the
step's `SHARE ROW EXCLUSIVE` already waits for; a reader holds `ACCESS SHARE`, which only the
`ADD`'s `ACCESS EXCLUSIVE` waits for. When the server cancels the step (SQLSTATE 40P01), the build returns
`executor.ErrPartitionedForeignKeyDeadlocked`, code `partitioned-foreign-key-deadlocked`, which
is not permanent: the step's transaction rolled back, so the parent has no foreign key and every
leaf keeps its validated one, and a rerun finds each leaf done and adopts them all
(`TestAddPartitionedForeignKeyParentStepDeadlock`). The build does not retry by itself: the
other transaction is the application's, and only a rerun after it ends gets past it.

A sub-partitioned partition's step carries this code too: its `LOCK TABLE` takes the partitions
under it one by one, so a transaction that writes one of them and then another can deadlock with
it (`TestAddPartitionedForeignKeySubPartitionLockDeadlock`). A leaf step carries it as well: its
`ADD FOREIGN KEY` takes the leaf's `SHARE ROW EXCLUSIVE` and then the referenced table's, so a
transaction that writes the referenced table and then that leaf can deadlock with it. The leaf's
`ADD ... NOT VALID` and its `VALIDATE CONSTRAINT` commit separately, and only the cancelled one
rolls back: a deadlock in the `ADD` leaves the leaf with no foreign key from the step
(`TestAddPartitionedForeignKeyLeafStepDeadlock`), and one in the `VALIDATE` leaves the leaf's
`NOT VALID` foreign key in place, still checking new writes
(`TestAddPartitionedForeignKeyLeafValidateDeadlock`). Either way a rerun resumes at that leaf,
adding or only validating its foreign key, and keeps every leaf already done.

## Resume decision on one leaf

| What the leaf has | Step |
| --- | --- |
| One matching foreign key, validated, attached to nothing | none (`found`) |
| One matching foreign key, `NOT VALID`, attached to nothing | `VALIDATE CONSTRAINT` (`validated`) |
| No matching foreign key, derived name free | `ADD ... NOT VALID`, then `VALIDATE` (`added`) |
| No matching foreign key, derived name held by another constraint | refused, `partitioned-foreign-key-name-taken` |
| Two or more matching foreign keys | refused, `partitioned-foreign-key-conflict` |
| A matching foreign key already attached to a parent's | refused, `partitioned-foreign-key-conflict` |
| A validated foreign key, attached to nothing, that matches but for its `ON DELETE` column list | refused, `partitioned-foreign-key-conflict` |
| A `NOT VALID` foreign key, attached to nothing, that matches but for its `ON DELETE` column list | left alone by the build; refused, `partitioned-foreign-key-conflict`, by the online attach's foreign key step |

"Matching" is the comparison the server makes before it adopts: the same referenced table, the
same referencing and referenced columns in order, the same `MATCH`, `ON UPDATE`, `ON DELETE`,
enforcement, and deferrability, plus the same `ON DELETE SET NULL` or `SET DEFAULT` column list
(PostgreSQL 15 and later), compared as the set of columns it names. On PostgreSQL 14 to 17 the
server adopts a validated foreign key attached to nothing without comparing that list, and takes
the first such key by name, so one that differs only in its list could be adopted in place of the
step's, and with it a delete rule the parent does not have. That key is refused: recreate it with
the requested list, or drop it, and rerun. The build leaves alone a foreign key of another list
that is `NOT VALID` or already attached to a parent's, which is not one the server adopts, as it
does foreign keys of another definition. PostgreSQL 14 has no column list, and the dry run and
the build refuse one there (`partitioned-foreign-key-unsupported-shape`). The build decides every
partition before its first leaf step, so a refusal on a late partition leaves the earlier ones as
they were.

The online attach gives a standalone table its parent's foreign keys through the same leaf step,
and there a `NOT VALID` foreign key of another list is refused too, on every major from 15. From
PostgreSQL 18 the attach adopts a `NOT VALID` foreign key and validates it under its
`ACCESS EXCLUSIVE` lock; on 15 to 17 it adopts only a validated one, but pg-sprite's check before
the `ATTACH` counts such a key on every major as one the attach may pick in place of the step's.
A foreign key the step added beside it would leave the table never ready, every rerun stopping
with the retryable `attach-partition-not-ready`, so the step refuses it first, permanently,
naming it and the `ON DELETE` form to recreate it with. Recreate it with the parent's list, or
drop it, and rerun. The step decides every parent foreign key before it adds the first, so this
refusal adds no foreign key; the attach's proof, `NOT NULL`, and index steps, which run before
it, keep what they built.

## Verified against PostgreSQL

Checked on PostgreSQL 14, 16, 17, and 18 in `psql` (three partitions, one million rows each), and
by the integration tests in `pkg/executor`, which CI runs on 14 to 18:

- Leaf `ADD FOREIGN KEY ... NOT VALID` holds `ShareRowExclusiveLock` on the leaf and on the
  referenced table, and scans nothing.
- Leaf `VALIDATE CONSTRAINT` holds `ShareUpdateExclusiveLock` on the leaf, `RowShareLock` on the
  referenced table, and `AccessShareLock` on its unique index. A writer's open transaction on the
  leaf does not hold it up.
- The parent's plain `ADD FOREIGN KEY` over validated leaf foreign keys holds
  `ShareRowExclusiveLock` on the parent and every leaf, and `ShareRowExclusiveLock` and
  `AccessExclusiveLock` on the referenced table: adopting a leaf's foreign key drops that foreign
  key's own action triggers on the referenced table. Its duration does not grow with rows (about
  2 ms at ten rows and at one million rows per leaf, against about 50 ms per leaf when it has to
  validate), and every leaf's foreign key keeps its OID and gets `conparentid`.
- The parent creates and validates a new foreign key on a leaf, under the parent's locks, and
  leaves the leaf's own beside it, when the leaf's differs in `ON DELETE`, `ON UPDATE`,
  deferrability, `MATCH`, or column order, and, on 14 to 17, when the leaf's is still `NOT VALID`.
  On 18 a `NOT VALID` leaf foreign key is adopted and validated under the parent's locks. The
  read-back catches each case: the adopted foreign key's OID is not the recorded one.
- With two matching leaf foreign keys, the parent adopts one and leaves the other, so the leaf
  step refuses that state before the parent's statement can choose.
- On 15 to 17, a validated leaf foreign key attached to nothing that differs from the parent's
  only in its `ON DELETE SET NULL` or `SET DEFAULT` column list is one the parent can adopt, so
  the build refuses it before any leaf step, and the parent's step refuses one that appears after
  the leaf steps. A `NOT VALID` one, or one already attached to a parent's, is not adopted.
- On 15 to 17, a partition's foreign key that carries the requested `ON DELETE SET NULL` column
  list is adopted, including on a partition whose columns are numbered differently from the
  parent's, and the parent's foreign key carries the same list
  (`TestAddPartitionedForeignKeyWithAnOnDeleteColumnList`).
- PostgreSQL 18 accepts `ADD FOREIGN KEY ... NOT VALID` on the parent (the same locks as the plain
  form, and no scan), and `VALIDATE CONSTRAINT` on the parent holds `ShareUpdateExclusiveLock`.
  The ordinary online route, `NOT VALID` then `VALIDATE`, therefore works there, and
  `AddPartitionedForeignKey` refuses PostgreSQL 18 and later with
  `partitioned-foreign-key-not-valid-supported` rather than keep a second path.

## Out of scope

- A foreign table partition (`foreign-table-partition`) and an unfinished detach
  (`partition-detach-pending`).
- A partitioned, foreign, or view referenced table, or a referenced table inside the tree
  (`partitioned-foreign-key-referenced-table`): the parent's statement would also clone the
  foreign key onto every referenced partition, which the build neither proves nor reads back.

## Routing from a desired file

A foreign key a desired file adds to a partitioned table plans as an `add-foreign-key` statement
whose referenced table the diff qualifies with the target schema, as it does for every added
foreign key, with the referenced columns the server prints. On PostgreSQL 14–17 the plan
(`diffplan.Plan`, through `plan.RouteDesiredPartitionedForeignKeyBuilds`) gives that statement
the execution `partitioned-foreign-key-build`, the same one `migrate --alter` plans, so `diff`,
`migrate --desired --dry-run`, and the fingerprint show the build. `migrate --desired` runs the
statement through `migrate.Run`'s routing below and ends in the same verdicts; its admission
checks `migrate.Options.Connection` before any statement runs, as for a partitioned index build.
A desired run has no admission between the plan and the run, so the plan routes only a foreign
key the build's static admission takes; one it does not, such as a foreign key that names a
column twice, keeps the `NOT VALID` plan and is refused as `unsupported-partitioned-parent`, class
`environmental`, before anything runs. On 18 nothing is routed.

The plan's routing reads the statement, not the catalog, so the refusals the build makes from the
catalog are read at admission instead. Before any statement runs, `migrate --desired`
(`migrate.RunDesired`, through `migrate.AdmitPlanPartitionedForeignKeys`) runs the build's own
catalog checks for every statement routed to it with `executor.AdmitPartitionedForeignKey`, which
resolves the referenced table and lists the tree as the build does (`resolveFKReference`,
`refuseFKTree`) in one bounded read, without the table lock. A foreign key to a partitioned,
foreign, or view table, including one that references the partitioned table itself or one of its
partitions, refuses the whole plan
(`unsupported-statement`, `capability-boundary`); a tree with a foreign-table partition or a
detach pending stops it as a failed result with no verdict, whose error wraps the build's
`ErrForeignTablePartition` or `ErrPartitionDetachPending`. Either way nothing has executed, so a desired file that
also adds a column does not keep the column. `migrate --desired --dry-run` runs the same checks
and prints the same result. The build makes the checks again under its lock when it runs, and
that reading decides; a tree that changes between admission and the build still stops there.

## Routing from `migrate --alter`

`migrate --alter` (`migrate.Run`) routes a lone `ADD FOREIGN KEY` without `NOT VALID` on a
partitioned table to `AddPartitionedForeignKeyAsStep` on PostgreSQL 14–17, on the submitted
statement (`preflight.RoutesToPartitionedForeignKeyBuild`), before the planner's plain-table
`NOT VALID` then `VALIDATE` steps meet the partitioned-parent refusal. On 18 those steps run as
they are. The route reads the server version before any lock, so on 18 the run never reaches
the build's lock. A host that chooses its own route asks
`executor.NeedsPartitionedForeignKeyBuild`, a read of the server version that takes no table
lock; the build still refuses 18 under its lock for a caller that did not ask. One cutoff,
`preflight.PartitionedNotValidForeignKeyMajor`, decides the route, the partitioned-parent
refusal of a `NOT VALID` foreign key, and the build's own check. A forced run and a submitted `NOT VALID` are not routed. The dry run plans the statement with the
execution `partitioned-foreign-key-build` and reports the build's shape refusals
(`not-add-foreign-key`, `partitioned-foreign-key-unsupported-shape`) and, through
`migrate.AdmitPartitionedForeignKeyCatalog` and `executor.AdmitPartitionedForeignKey`, the
build's refusal of the referenced table, with the verdict the apply
gives; a foreign-table partition or a pending detach ends the dry run in the build's error, as
the apply ends in a failed verdict. The parent's constraints are checked by the apply only, under
the build's lock. The build's catalog refusals are refusals when the build stopped before any partition got the foreign key,
and failed verdicts after; every other stop is a failed verdict with the executor's code
([schemabot-integration](schemabot-integration.md#outcomes-of-a-partitioned-foreign-key-build)).
