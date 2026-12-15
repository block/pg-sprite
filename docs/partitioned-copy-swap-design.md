# Copy-and-swap of a partitioned table

_Status: proposed, not built. The copy-and-swap preflight still refuses every partitioned
parent, partition, and inheritance member with `copy-and-swap-partitioned`. This page records
the shape a tree copy-and-swap would take and the order of the PRs that would build it. Where it
says nothing, the plain-table decisions in [copy-and-swap-design.md](copy-and-swap-design.md)
hold unchanged._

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

A retype of an indexed column that PostgreSQL could relabel without a rewrite already has a
partitioned route of its own (the online partitioned retype). It does not need this design.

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
- `CREATE TABLE ... PARTITION OF s FOR VALUES <pg_get_expr(relpartbound)>` clones those indexes
  onto each new leaf. `DEFAULT` round-trips the same way.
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
  (`copy-and-swap-partition-schema`).

Every other v1 shape rule applies to the root and to every leaf: replica identity `DEFAULT` or
`FULL` on each leaf, and no triggers, rules, dependent views, foreign publications, subscriptions,
or row-type dependents anywhere in the tree. A refusal names the leaf that fails it.

### P2 — Build the shadow tree by execute-and-introspect

Under `SET LOCAL ROLE <owner>`, in one transaction:

1. `CREATE TABLE <shadow> (LIKE <root> INCLUDING ALL EXCLUDING IDENTITY) PARTITION BY
   <pg_get_partkeydef(root)>`.
2. For each partition, parents before children: `CREATE TABLE <shadow leaf> PARTITION OF
   <shadow parent> FOR VALUES <pg_get_expr(relpartbound)>` (or `DEFAULT`). A sub-partitioned
   partition takes `PARTITION BY <its own partkeydef>`.
3. For each leaf-only index (an index of a leaf attached to no parent index), its
   `pg_get_indexdef`, retargeted to the shadow leaf through `pkg/statement`.
4. The gated user statement, retargeted to the shadow parent (D1's single-field edit).

A leaf whose own columns, constraints, or storage parameters differ from what step 2 gives it is
refused (`copy-and-swap-partition-local`), naming the difference. Mirroring each kind of
leaf-local object is a later extension.

The proof (`VerifiedShadow`) grows a tree section: for each source leaf, its shadow leaf, its
bound text, and its parent. The build and a resume both recompute it from the catalog, and the
cutover compares it again under the lock.

Leaves and their indexes get D8's deterministic bounded names, with the leaf's ordinal in the
proof as the varying part, so no source name can be refused for length.

### P3 — Copy one leaf at a time, chunked by the leaf's primary key

Every unique index on a partitioned table includes the partition key, so a partitioned table's
single-column primary key is its partition key. Phase 1 therefore accepts the D4 key unchanged:
one `smallint`, `integer`, or `bigint` primary-key column. That is a tree partitioned by that
column (`RANGE (id)` or `HASH (id)`).

The copier walks the leaves in proof order and each leaf in key order, reading the source leaf
and writing through the shadow parent. The shadow's own bounds route each row to the mirror leaf.
A row that has no partition fails the chunk with the server's error, which also catches a bound
mismatch the proof missed. The checkpoint records a watermark per leaf (P6).

### P4 — Publish the leaves and judge each change against its leaf's watermark

The route creates its publication `FOR TABLE <root>` without `publish_via_partition_root`. Each
change then arrives under the leaf's OID. The decoder maps it to the leaf's proof ordinal and
judges it against that leaf's watermark under CO-4:

- a change in a leaf already copied is applied;
- one in a leaf not reached yet is discarded, since the copy will read it;
- one in the leaf being copied is judged by key, as on a plain table.

A row moving between partitions is a DELETE in its old leaf and an INSERT in its new one. Each half
is judged against its own leaf, the same per-key rule D4 already applies to a key-moving UPDATE.
The applier writes through the shadow parent, so the server routes each image.

`publish_via_partition_root = true` was rejected: it reports the root's OID, so the decoder would
have to evaluate the partition bounds itself to find the leaf, and it lists only the root, which
hides a partition attached later.

### P5 — Detect a tree change and stop

Partition maintenance is DDL, and logical decoding does not carry DDL. A partition attached,
detached, or dropped during a run changes which rows exist without a single decoded change:

| Source change | What the shadow sees | Detected by |
| --- | --- | --- |
| `ATTACH PARTITION` / `CREATE ... PARTITION OF` | inserts into a range the shadow has no leaf for, or into the shadow's `DEFAULT` | the tree check, then the applier's "no partition" error |
| `DETACH PARTITION` / `DROP TABLE` of a leaf | nothing: the rows leave the source silently | the tree check, then the checksum |
| `SPLIT` / `MERGE PARTITIONS` (PostgreSQL 17+) | both of the above | the tree check |

The tree check reads the leaf OIDs, parents, and bound texts, compares them with the proof, and
runs at each checkpoint write and again under the cutover lock. On a difference it stops the run
with the typed `copy-and-swap-partition-drift`, naming the leaves added or gone. The run keeps the
shadow for a `--restart`, which rebuilds the tree. pg-sprite's advisory lock already keeps a
second pg-sprite run off the table. An operator's own partition maintenance needs to be paused for
the run, and [copy-and-swap.md](copy-and-swap.md) would say so.

### P6 — Keep the checkpoint per leaf

The `pgsprite_checkpoint` row gains a `leaf_progress` column: per leaf ordinal, the copied
watermark and whether its checksum passed. This is an additive column under ST-10, which an older
engine refuses. A resume rebuilds nothing it can verify: it re-mints the tree proof, refuses on
drift (P5), and continues from each leaf's watermark.

### P7 — Verify each leaf

The checksum pass of D7 runs per leaf pair, source leaf against shadow leaf, through the
destination types. Leaves are the natural unit here: they bound each pass's snapshot, and they
let a failure name the leaf. The carry keys the cutover re-reads (step 2 of the cutover
transaction) are kept per leaf too.

### P8 — Swap the root, then restore every leaf's name

Under the D16 wait and one `ACCESS EXCLUSIVE` lock statement on the source root and the shadow
root (each recurses to its partitions), one transaction:

1. Drains the stream, re-runs the shape check and the tree check (P5), and re-verifies the proofs.
2. Renames the source root and its indexes to `_old` names, and the shadow root to the source's
   name, as D8 does for a plain table.
3. Renames each source leaf and its indexes to deterministic `_old` names, then each shadow leaf
   and its indexes to the names the source leaf held, paired by proof ordinal. Without this step
   the live tree's partitions would carry shadow names, which breaks every operator, tool, and
   query that names a partition.
4. Hands off the root's identity or shared sequence (D5). A partitioned table's identity sequence
   belongs to the root.
5. Rechecks the catalog identities, the leaf names included, and commits.

Step 3 is two catalog renames per leaf, plus two per index. A tree of a few hundred leaves stays
a catalog-only transaction, but it grows with the tree while every reader waits. The route
therefore takes a ceiling on the leaf count (`--max-partitions`, default to be measured) and
refuses a larger tree up front (`copy-and-swap-partition-count`).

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
| 1 — tree copy-and-swap | P1–P8 for a tree keyed by one integer column | a general or `USING` retype on such a tree; phase 0's changes on such a tree |
| 2 — composite and non-integer keys | keyset chunking on the full primary key in row-comparison order, for plain tables and trees | the usual time-partitioned table, whose key is `(..., created_at, id)` |
| 3 — outgoing foreign keys | P9's shadow foreign key build | a tree that references another table |

Buzz's `events` table needs phases 0, 1, 2, and 3. Its primary key is
`(community_id uuid, created_at timestamptz, id bytea)`, partitioned by `RANGE (created_at)`, and
it references `communities`.

## PR plan for phase 1

Each PR leaves the route refusing partitioned tables until the last one opens it.

1. Preflight: read the tree's shape (leaves, parents, bounds, depth, per-leaf replica identity,
   leaf-only indexes, leaf-local objects) and add P1's typed causes. The route still refuses
   every tree with `copy-and-swap-partitioned`. The new causes are reported beside it.
2. Shadow tree build and its proof (P2), tested on its own against a real server.
3. Checkpoint `leaf_progress` (P6), additive.
4. Per-leaf copier (P3).
5. Decoder and applier leaf mapping (P4).
6. Per-leaf checksum (P7).
7. Tree drift check at checkpoints (P5).
8. Cutover with leaf renames, the leaf-count ceiling, and the tree check under the lock (P8).
9. Open the route for phase 1's shape, with dry-run and capabilities rows, and live verification
   on PostgreSQL 14, 16, and 18.

## Still refused after phase 1

- A partition as the target, inheritance trees, foreign-table partitions, and leaves in another
  schema (P1).
- Leaf-local columns, constraints, and storage parameters (P2).
- Composite and non-integer keys (phase 2), and outgoing foreign keys (phase 3).
- Incoming foreign keys, by design (P9).
- Trees above the leaf-count ceiling (P8).

## Open questions

- The `--max-partitions` default: measure the step-3 rename transaction at 100, 500, and 1,000
  leaves on PostgreSQL 14 and 18.
- Whether to copy leaves in parallel. Phase 1 copies one at a time under the existing throttle.
- Whether the route should mirror leaf-local `CHECK` constraints instead of refusing them. They
  are common on trees that were attached from standalone tables.
