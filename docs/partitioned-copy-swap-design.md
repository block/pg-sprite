# Copy-and-swap of a partitioned table

_Status: phase 1 is being built as a stack of PRs ([PR plan](#pr-plan-for-phase-1)). Until the
last one opens the route, the copy-and-swap preflight still refuses every partitioned parent,
partition, and inheritance member with `copy-and-swap-partitioned`. This page records the shape a
tree copy-and-swap takes and the order of the PRs that build it. Where it says nothing, the
plain-table decisions in [copy-and-swap-design.md](copy-and-swap-design.md) hold unchanged._

## Problem

Some changes rewrite every row, and on a partitioned table PostgreSQL rewrites every partition
while it holds `ACCESS EXCLUSIVE` on the whole tree. pg-sprite runs those changes on a plain table
through copy-and-swap: it builds a shadow table of the new shape, copies the rows in chunks,
replays concurrent writes from logical decoding, verifies, and swaps the shadow in by rename. On a
partitioned table the route refuses. Once the plain executor carries a change, this is the only
way to run it online on a partitioned table:

| Change | Plain table today | Partitioned table today |
| --- | --- | --- |
| `ALTER COLUMN ... TYPE`, general or with `USING` | ✅ preview | refused, `copy-and-swap-partitioned` |
| `ADD COLUMN ... GENERATED ... STORED`, `SET EXPRESSION` | 🟡 route refuses | refused |
| `ADD COLUMN` with a volatile default, identity, or `serial` | 🟡 route refuses | refused |
| `ADD COLUMN` of a domain with a `CHECK` or `NOT NULL` | 🟡 route refuses | refused |
| A relabel-able retype of a column a constraint's partitioned index reads | ✅ native | refused, `partitioned-index-rebuild` |

A relabel-able retype of a column that only plain or unique partitioned indexes read already runs
online on a partitioned table, as the partitioned retype (see
[limitations.md](limitations.md), "Retyping a column a partitioned parent's index reads"). It
builds a copy of each partition's index concurrently and swaps the copies in, so it does not need
this design. An index that backs a primary key, unique, or exclusion constraint cannot be swapped
that way, and the last row of the table is the change this design runs online for it.

The 🟡 rows are not a partitioning problem. The plain executor does not carry them yet, and a tree
copy-and-swap inherits whatever the plain executor carries. Buzz's `events.search_tsv` change is
one of these: a stored generated column on a partitioned table. It needs the plain
generated-column support, this design, and two extensions of v1's table shape (see
[Phases](#phases)).

## A partitioned table is a tree, not a table

A partitioned parent stores no rows. Its partitions (leaves) do, each a table with its own heap,
indexes, and replica identity, and a partition can itself be partitioned. `pg_inherits` binds
each partition to its parent by OID, not by name. Each step of copy-and-swap therefore changes as
follows:

| Step | Plain table | Partition tree |
| --- | --- | --- |
| Shadow | `CREATE TABLE (LIKE ...)`, then the user's statement | a mirror tree: the parent with the same partition key, every partition with the same bound, recursively, then the user's statement on the shadow parent |
| Copy | one PK-range walk | one walk per leaf |
| Capture | a publication on the table | a publication on the parent, reporting each leaf's OID |
| Verify | one checksum | one checksum per leaf |
| Swap | rename source and shadow, and their indexes | rename the parents, then each leaf and its indexes |
| Drift | the shape check under the lock | the shape check plus the tree's membership and bounds |

These were checked on PostgreSQL 16 for this page:

- `CREATE TABLE s (LIKE p INCLUDING ALL)` on a partitioned `p` builds a plain table, since `LIKE`
  never copies the partition key. The same statement with
  `PARTITION BY <pg_get_partkeydef(p)>` builds a partitioned parent whose primary key and indexes
  are partitioned indexes.
- `CREATE TABLE ... PARTITION OF s <pg_get_expr(relpartbound)>` clones those indexes onto each
  new leaf. `pg_get_expr` returns the whole clause (`FOR VALUES FROM ('0') TO ('100')`, or
  `DEFAULT`), so the build appends it as it is.
- A partition left behind by a cancelled `DETACH PARTITION ... CONCURRENTLY` stays in
  `pg_inherits` with `inhdetachpending = true`, its bound unchanged, and the tree no longer reads or
  writes it. `DROP TABLE` of the root drops it too.
- An index created on one leaf alone is not copied by `LIKE`.
- `ALTER TABLE s ADD COLUMN ... GENERATED ALWAYS AS (...) STORED` on the shadow parent adds the
  column to every leaf.
- `ALTER TABLE p RENAME` moves the whole tree with the parent. The leaves keep their names.
- A publication `FOR TABLE p` lists every leaf in `pg_publication_tables` and decodes each change
  under the leaf's OID. With `publish_via_partition_root = true` it lists only `p`, and every change
  carries `p`'s OID, so the stream no longer says which leaf a row came from.
- An `UPDATE` that moves a row to another partition decodes as a DELETE on the old leaf and an
  INSERT on the new one, under either setting.

## Decisions

### P1 — The target is the root of a declarative tree

The route takes the root partitioned parent. It refuses:

- a partition as the target, even a sub-partitioned one, since its parent's rows and partition
  key bind its shape (`copy-and-swap-partition-target`, naming the root);
- an inheritance tree, which has no partition bounds to mirror (`copy-and-swap-partitioned`, as
  today);
- a tree with a foreign-table partition, since the copy cannot write into it and the swap cannot
  rename it locally (`copy-and-swap-partition-foreign`);
- a tree with a leaf outside the root's schema, so the shadow needs `CREATE` on one schema only
  (`copy-and-swap-partition-schema`);
- a tree with a partition owned by another role than the root, since the copy reads every leaf
  as the root's owner (`copy-and-swap-partition-owner`);
- a tree with a partition whose `DETACH PARTITION ... CONCURRENTLY` did not finish
  (`copy-and-swap-partition-detach-pending`, naming the partition and the
  `DETACH PARTITION ... FINALIZE` that clears it). The tree no longer reads that partition's rows,
  so copying it would bring them back into the live tree, and dropping the old tree after the swap
  would drop the table the operator was detaching. The shipped partition executors refuse the same
  state (`partition-detach-pending`);
- a tree with more leaves than the run's ceiling (`copy-and-swap-partition-count`, P8).

Every other v1 shape rule applies to the root and to every leaf: replica identity `DEFAULT` or
`FULL` on each leaf, and no triggers, rules, dependent views, foreign publications, subscriptions,
or row-type dependents anywhere in the tree. A refusal names the leaf that fails it.

### P2 — Build the shadow tree by execute-and-introspect

Under `SET LOCAL ROLE <owner>`, in one transaction:

1. `CREATE TABLE <shadow> (LIKE <root> INCLUDING ALL EXCLUDING IDENTITY) PARTITION BY
   <pg_get_partkeydef(root)>`.
2. For each partition, parents before children: `CREATE TABLE <shadow leaf> PARTITION OF
   <shadow parent> <pg_get_expr(relpartbound)>`. A sub-partitioned partition takes
   `PARTITION BY <its own partkeydef>`.
3. The gated user statement, retargeted to the shadow parent (D1's single-field edit).

A partition that carries anything of its own that step 2 does not give it is refused
(`shadow-partition-local`), naming the partition and what it carries: an index attached to no
parent index, a `CHECK` constraint, a column default or `NOT NULL` its parent lacks, storage
parameters, another tablespace than its parent's, explicit grants, or row-level security and
policies. Mirroring leaf-local objects is a later extension.

Each leaf also gets what D2 replicates by hand for a plain table and what `PARTITION OF` does not
give it: the source leaf's replica identity (`FULL` as well as `DEFAULT`), its comment, and its
grants, reset to the source leaf's so the owner's default privileges grant no role the source
leaf did not. ST-5 compares these per leaf before the swap, as it does for a plain table's shadow.

The proof grows a tree section: for each source partition, its shadow partition, its parent, its
bound text, and its own partition key if it is sub-partitioned, each paired by OID. The build and a
resume both recompute it from the catalog (a resume through `InspectShadowTree`, which reports a
pairing that no longer holds as `partition-tree-drift`), and the cutover compares it again under
the lock. `DropShadow` drops a shadow tree's root, and with it every shadow partition, once the
name is a shadow name and the root is owned by the run's owner.

Every shadow partition gets D8's deterministic bounded name, `ShadowName` of the source
partition's name, so no source name can be refused for length.

### P3 — Copy one leaf at a time, chunked by the leaf's primary key

Every unique index on a partitioned table includes the partition key, so a partitioned table's
single-column primary key is its partition key. Phase 1 therefore accepts the D4 key unchanged:
one `smallint`, `integer`, or `bigint` primary-key column. That is a tree partitioned by that
column (`RANGE (id)`, `LIST (id)`, or `HASH (id)`).

PostgreSQL never retypes a partition key column (`cannot alter column "id" because it is part of
the partition key`), and the planner refuses that change as `partition-key`. Phase 1 therefore
retypes only the columns of such a tree that are not its key. D4's headline case, `integer` to
`bigint` on the primary key, is not a phase 1 change on a tree: it needs a new tree partitioned
by the new column, which this design does not build.

The copier walks the leaves in proof order and each leaf in key order. It copies one leaf pair at
a time, reading the source leaf and writing straight into its shadow leaf, and every chunk
confirms in its own transaction that the two are still a partition of the source root and of the
shadow root. The checkpoint records a frontier per leaf (P6).

### P4 — Publish the leaves and judge each change against its leaf's watermark

The route creates its publication `FOR TABLE <root>` without `publish_via_partition_root`. Each
change then arrives under the leaf's OID. The decoder names the leaf on the change, and the
applier judges it against that leaf's frontier under CO-4:

- a change in a leaf already copied is applied;
- one in a leaf not reached yet is discarded, since the copy will read it;
- one in the leaf being copied is judged by key, as on a plain table.

A row moving between partitions is a DELETE in its old leaf and an INSERT in its new one. Each half
is judged against its own leaf, the same per-key rule D4 already applies to a key-moving UPDATE.
The applier writes through the shadow parent, so the server routes each image.

`publish_via_partition_root = true` was rejected: it reports the root's OID, so the decoder would
have to evaluate the partition bounds itself to find the leaf each change belongs to.

### P5 — Detect a tree change and stop

Partition maintenance is DDL, and logical decoding does not carry DDL. A partition attached,
detached, or dropped during a run changes which rows exist without a single decoded change:

| Source change | What the shadow sees | Detected by |
| --- | --- | --- |
| `ATTACH PARTITION` / `CREATE ... PARTITION OF` | inserts into a range the shadow has no leaf for, or into the shadow's `DEFAULT` | the tree check, then the applier's "no partition" error |
| `DETACH PARTITION` / `DROP TABLE` of a leaf | nothing: the rows leave the source silently | the tree check, then the checksum |
| `DETACH PARTITION ... CONCURRENTLY` begun during the run, finished or not | nothing: the leaf keeps its OID and bound while it is pending, and the tree stops reading it | the tree check, which reads `inhdetachpending` |
| a partition renamed, moved to another schema, or attached again under another bound or parent | rows the shadow's bounds route differently, or a leaf the swap cannot name | the tree check |

No released PostgreSQL, through 18, has `SPLIT PARTITION` or `MERGE PARTITIONS`: the grammar
pg-sprite parses with rejects both. A server that adds them changes the tree's partitions, which
the tree check sees as partitions added and gone.

The tree check reads every partition's OID, name, schema, parent, bound text, partition key, and
whether its detach is pending, compares them with the proof, and runs at each checkpoint write and
again under the cutover lock. On a difference it stops the run with the typed
`partition-tree-drift`, naming every partition added, gone, or changed. The run keeps the shadow
for a `--restart`, which rebuilds the tree. The cutover gate also reads the shadow tree and
refuses it the same way when its partitions no longer pair with the source partitions the build
recorded, or a pair's shadow partition is no longer the relation the build created: a table
attached to the shadow root would bring unverified rows live, and a renamed or replaced shadow
partition is not the one its leaf proof verified.

pg-sprite's advisory lock keeps a second pg-sprite run that names the root off the tree. A run
that names a partition takes that partition's key instead, so pg-sprite runs on the partitions
need to be paused for the run as much as an operator's own partition maintenance, and
[copy-and-swap.md](copy-and-swap.md) would say so.

### P6 — Keep the checkpoint per leaf

The `pgsprite_checkpoint` row gains a `partition_progress` column: per source leaf, by name, the
landed frontier and whether its checksum passed. A run that keeps it leaves the table-wide
watermark empty, so a resume never has two frontiers to choose between. This is an additive
column under ST-10, which an older engine refuses. A resume rebuilds nothing it can verify: it
re-mints the tree proof, refuses on drift (P5), and continues from each leaf's frontier.

### P7 — Verify each leaf

The checksum pass of D7 runs per leaf pair, source leaf against shadow leaf, through the
destination types. Leaves are the natural unit here: they bound each pass's snapshot, and they
let a failure name the leaf. The carry keys the cutover re-reads (step 2 of the cutover
transaction) are kept per leaf too.

### P8 — Swap the root, then restore every leaf's name

Before the swap, under the capture, the route runs `ANALYZE` on the shadow root, which fills the
root's statistics and every shadow leaf's in one statement, as the plain route analyzes its
shadow. Without it every shadow leaf starts with `reltuples = -1` and the root with no
`pg_stats` rows, and the planner plans the first queries after the swap blind.

The D16 wait judges holders on every partition of both trees as well as on the two roots. A
session that reads a leaf by name holds `ACCESS SHARE` on that leaf and nothing on the root, so a
wait that looked only at the roots would let the swap's lock queue behind it and stall every
reader of the tree behind the swap.

Then, under one `ACCESS EXCLUSIVE` lock statement on the source root and the shadow root (each
recurses to its partitions), one transaction:

1. Drains the stream, re-runs the shape check and the tree check (P5), re-verifies the proofs,
   compares each leaf's fidelity facts (P2) with its shadow leaf's, and refuses a shadow leaf that
   now carries something of its own, such as a `CHECK` constraint added to it after the gate.
2. Renames the source root and its indexes to `_old` names, and the shadow root to the source's
   name, as D8 does for a plain table.
3. Renames every source partition, sub-partitioned ones included, and its indexes to
   deterministic `_old` names, then each shadow partition and its indexes to the names the source
   partition held, paired by OID through the proof. Without this step the live tree's partitions
   would carry shadow names, which breaks every operator, tool, and query that names a partition.
4. Hands off the root's identity or shared sequence (D5). A partitioned table's identity sequence
   belongs to the root.
5. Rechecks the catalog identities, the partition names included, and commits.

Step 3 is two catalog renames per partition, plus two per index. A tree of a few hundred leaves
stays a catalog-only transaction, but it grows with the tree while every reader waits. The route
therefore takes a ceiling on the leaf count (`--max-partitions`, default 256 until it is measured)
and refuses a larger tree up front (`copy-and-swap-partition-count`).

After the commit, D9 drops the old root, which drops its partitions with it, in a separate
bounded statement.

### P9 — Foreign keys

Incoming foreign keys stay refused (`copy-and-swap-foreign-keys`). A key into the tree is bound
to the old root's OID and would follow it to `_old`.

Outgoing foreign keys are refused in phase 1, as on a plain table. Phase 3 carries them: the
shadow tree is given each outgoing key through the existing partitioned foreign key build (each
leaf `NOT VALID`, validated online, then adopted by the parent), and the old tree's keys go with
it when it is dropped. The parent's adopt step locks the referenced table briefly, the same lock
the shipped build takes.

## Phases

| Phase | Delivers | Needed for |
| --- | --- | --- |
| 0 — plain executor | generated `STORED` columns, `SET EXPRESSION`, volatile defaults, domain columns, on plain tables | every 🟡 row above, partitioned or not |
| 1 — tree copy-and-swap | P1–P8 for a tree keyed by one integer column | a general or `USING` retype, or a relabel-able retype a constraint's index reads, of any column of such a tree but its key; phase 0's changes on such a tree |
| 2 — composite and non-integer keys | keyset chunking on the full primary key in row-comparison order, for plain tables and trees | the usual time-partitioned table, whose key is `(..., created_at, id)` |
| 3 — outgoing foreign keys | P9's shadow foreign key build | a tree that references another table |

Buzz's `events` table needs phases 0, 1, 2, and 3. Its primary key is
`(community_id uuid, created_at timestamptz, id bytea)`, partitioned by `RANGE (created_at)`, and
it references `communities`.

## PR plan for phase 1

Each PR leaves the route refusing partitioned tables until the last one opens it. Each is stacked
on the one before it.

| # | Delivers | Decision | PR |
| --- | --- | --- | --- |
| 1 | Preflight causes for the tree shapes the route refuses | P1 | [#853](https://github.com/block/pg-sprite/pull/853) |
| 2 | Per-partition shape check: every v1 rule judged across the partitions | P1 | [#855](https://github.com/block/pg-sprite/pull/855) |
| 3 | Shadow tree build, the leaf-local refusal, and the tree proof | P2 | [#858](https://github.com/block/pg-sprite/pull/858) |
| 4 | Checkpoint `partition_progress`, additive | P6 | [#861](https://github.com/block/pg-sprite/pull/861) |
| 5 | The tree's root proven as a copy-and-swap target, disk headroom summed over its leaves | P1 | [#864](https://github.com/block/pg-sprite/pull/864) |
| 6 | Per-leaf copier | P3 | [#865](https://github.com/block/pg-sprite/pull/865) |
| 7 | Decoder names each change's leaf | P4 | [#870](https://github.com/block/pg-sprite/pull/870) |
| 8 | Applier judges each change against its own leaf's frontier | P4 | [#871](https://github.com/block/pg-sprite/pull/871) |
| 9 | Catch-up over every leaf | P4 | [#872](https://github.com/block/pg-sprite/pull/872) |
| 10 | Per-leaf checksum | P7 | [#873](https://github.com/block/pg-sprite/pull/873) |
| 11 | Tree drift check | P5 | [#875](https://github.com/block/pg-sprite/pull/875) |
| 12 | Partition and index renames across the swap | P8 | [#876](https://github.com/block/pg-sprite/pull/876) |
| 13 | The leaf-count ceiling | P8 | [#877](https://github.com/block/pg-sprite/pull/877) |
| 14 | Shadow tree build with the user's statement applied, and the leaf pairs it yields | P2 | [#878](https://github.com/block/pg-sprite/pull/878) |
| 15 | Inspect and drop a shadow tree, for a resume, `--restart`, and `Runner.Discard` | P2 | [#880](https://github.com/block/pg-sprite/pull/880) |
| 16 | Tree cutover gate and swap: holders on every partition, `ANALYZE`, renames, the old tree dropped | P8 | to come |
| 17 | Refuse a detach-pending partition up front, and in the tree check | P1, P5 | to come |
| 18 | Leaf fidelity: each leaf's replica identity, comment, and grants mirrored and compared | P2, P8 | to come |
| 19 | Quiesced tree runner: per-leaf copy, progress, and checksum, then the swap | P3, P6, P7 | to come |
| 20 | Live tree runner: the tree catch-up and per-leaf live verify | P4, P7 | to come |
| 21 | Open the route for phase 1's shape: front doors, `--max-partitions`, dry-run and capabilities rows, live verification on PostgreSQL 14, 16, and 18 | all | to come |

## Still refused after phase 1

- A partition as the target, inheritance trees, foreign-table partitions, leaves in another
  schema or owned by another role, and partitions whose detach did not finish (P1).
- A retype of the partition key column (P3).
- Partitions with indexes, constraints, defaults, storage, grants, or row-level security of their
  own (P2).
- Composite and non-integer keys (phase 2), and outgoing foreign keys (phase 3).
- Incoming foreign keys, by design (P9).
- Trees above the leaf-count ceiling (P8).

## Open questions

- The `--max-partitions` default: measure the step-3 rename transaction at 100, 500, and 1,000
  leaves on PostgreSQL 14 and 18.
- Whether to copy leaves in parallel. Phase 1 copies one at a time under the existing throttle.
- Whether the route should mirror leaf-local `CHECK` constraints instead of refusing them. They
  are common on trees that were attached from standalone tables.
