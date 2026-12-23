# PostgreSQL online DDL operations reference

The PostgreSQL equivalent of MySQL's
[InnoDB Online DDL Operations](https://dev.mysql.com/doc/refman/8.4/en/innodb-online-ddl-operations.html).

PostgreSQL has **no** `ALGORITHM={INSTANT,INPLACE,COPY}` knob. What matters instead is:

1. **Which lock level** the DDL acquires, and
2. **Whether it rewrites the table** (or does a full scan), and therefore how long it holds
   that lock.

These are exactly the two dimensions MySQL lets authors *assert* with `ALGORITHM=` and
`LOCK=` (failing closed when either can't be honored). PostgreSQL offers no such clause —
pg-sprite's `diff` and `migrate --dry-run` are that missing declaration: they classify
and route the change, and `migrate` executes it on the route they report.

The rest of this document breaks down both dimensions per operation.

## The three buckets: what MySQL's `ALGORITHM` states map to

MySQL 8.0 asserts one of three work-done states per `ALTER`: `INSTANT` (metadata only),
`INPLACE` (rebuilt in place — usually a full scan, sometimes a rebuild — while DML continues),
and `COPY` (a full table copy). In practice MySQL tooling treats this as binary — INSTANT, or
a copy — because INPLACE on a large table costs about what COPY does.

PostgreSQL has the same three states; it just does not name them. Crossing the two axes
above (lock × work done) gives exactly three buckets every DDL in this reference falls into:

| Bucket | Work done | Lock | MySQL analog | Examples | pg-sprite route |
| --- | --- | --- | --- | --- | --- |
| **Catalog-only** | none — a catalog entry changes; no row is read or written | brief `ACCESS EXCLUSIVE` (milliseconds once acquired) | `ALGORITHM=INSTANT` | `ADD COLUMN` (nullable or constant default), `DROP COLUMN`, `SET/DROP DEFAULT`, `DROP NOT NULL`, renames, [binary-coercible type changes](binary-coercible-type-changes.md) | native, as written |
| **Full scan, no rewrite** | every row is *read* (to validate or to build an index); the heap is not rewritten | native online forms hold `SHARE UPDATE EXCLUSIVE` for the scan; the as-written forms hold a blocking lock for the whole scan | `ALGORITHM=INPLACE` | `SET NOT NULL`, `ADD CONSTRAINT … CHECK/FOREIGN KEY`, `ADD CONSTRAINT … UNIQUE`, `CREATE INDEX` | native, **safer sequence** substituted (`NOT VALID` + `VALIDATE`, `CONCURRENTLY` + `USING INDEX`) |
| **Full rewrite** | every row is *written* into a new heap; all indexes rebuilt | `ACCESS EXCLUSIVE` for the whole rewrite | `ALGORITHM=COPY` | `ALTER COLUMN TYPE` (non-coercible), `ADD COLUMN … DEFAULT <volatile>`, `ADD COLUMN … GENERATED … STORED`, `SET TABLESPACE` (of a table with storage; on a partitioned parent it is catalog-only), `VACUUM FULL`/`CLUSTER` | **copy-and-swap** — runs a general `ALTER COLUMN TYPE` when the run opens the preview route with `--copy-and-swap`; the other rewrites refuse `backend-unavailable` ([copy-and-swap.md](copy-and-swap.md)) |

Two things fall out of this. For a coarse "does this cost scale with table size?" question,
the last two buckets answer alike — only the first is free. For deciding *how* to run the
change, the split between the second and third bucket is what matters: the second bucket
nearly always has a native online form that keeps DML flowing (the lock, not the scan, was
the problem — exclusion constraints are the notable exception); the third has none, and only
a copy-and-swap avoids the long exclusive lock. The
plan report's `decisions[].reason` vocabulary
([plan-report.md](plan-report.md#planner-decision-reasons-decisionsreason)) is this table
made machine-readable: `metadata-only` / `fast-default` / `binary-coercible` are the first
bucket; `safer-idiom` is the second; `no-online-form` is the third, a drop of a partitioned
table's index, whose only native form blocks ([below](#no-online-form)); `online-idiom`
spans the first and second buckets —
`NOT VALID`, `DROP INDEX CONCURRENTLY`, and `DETACH PARTITION CONCURRENTLY` read no rows,
while `CREATE INDEX CONCURRENTLY` and `VALIDATE CONSTRAINT` read every row; `ADD CONSTRAINT …
USING INDEX` is catalog-only when adopting an existing unique index as `UNIQUE`, but scans the
full heap under `ACCESS EXCLUSIVE` when adopting it as a `PRIMARY KEY` on a nullable column
because PostgreSQL validates `NOT NULL` — reach `NOT NULL` first as described in
[safer sequences](safer-sequences.md#the-substitutions-the-planner-makes-today). See the per-operation table.
`type-rewrite` / `volatile-default` / `generated-stored` / `relocation` are the third bucket.
The remaining reasons are first-bucket by cost but carry a warning the cost alone does not:
`partition-parent-lock` (a new partition takes a brief `ACCESS EXCLUSIVE` on the parent, so
the lock queue below applies to every query on the parent) and `app-breaking-rename` (the
catalog change is instant; the running application code that still uses the old name is
what breaks, so `migrate` refuses it as `rewrite-required` unless forced). `replica-identity` is a refusal: the operation would drop what the table's
replica identity index keys on. `dependent-view` is a refusal too: the operation retypes or
drops a column a view reads, which PostgreSQL refuses, and `dependent-policy`,
`dependent-trigger`, `dependent-rule`, `dependent-publication`, `dependent-generated-column`, and
`partition-key` are the same refusal for a column a row-level security policy, a trigger, a
rewrite rule, a publication's column list or row filter, a generated column, or a partition key depends on. `not-null-without-default` is a refusal: the operation adds a `NOT NULL` column
that nothing fills to a table with rows, which PostgreSQL refuses. `column-limit` is a refusal:
the operation adds a column to a table that has no column number left. `tablespace-not-found`
and `tablespace-create-denied` are refusals: a `SET TABLESPACE` on a partitioned parent names a
tablespace the server does not have, or one the role may not use. `cascading-drop` is a
refusal as well:
the drop's `CASCADE` would also drop objects outside the statement. `unsupported-operation` means the planner does not recognize the operation or
knows no safe path for it. The exclusion-constraint carve-out above is a known full-scan cost
with no online path, not an operation with no cost bucket.

The MySQL-side detail — how `ALGORITHM=` and `LOCK=` are asserted and how the two engines'
lock models line up — is in
[mysql-vs-postgresql.md](mysql-vs-postgresql.md#how-online-ddl-is-expressed).

## Table of contents

- [The three buckets: what MySQL's `ALGORITHM` states map to](#the-three-buckets-what-mysqls-algorithm-states-map-to)
- [Lock levels (weakest → strongest)](#lock-levels-weakest--strongest)
- [Why DDL is dangerous: the lock queue](#why-ddl-is-dangerous-the-lock-queue)
- [Column operations](#column-operations)
- [Index operations](#index-operations)
- [Constraint operations](#constraint-operations)
- [Table / partition operations](#table--partition-operations)
- [The headline takeaway (what the engine must cover)](#the-headline-takeaway-what-the-engine-must-cover)
- [Aurora PostgreSQL specifics](#aurora-postgresql-specifics)
- [Dry-run diagnostic codes](#dry-run-diagnostic-codes)

## Lock levels (weakest → strongest)

```
ACCESS SHARE  <  ROW SHARE  <  ROW EXCLUSIVE  <  SHARE UPDATE EXCLUSIVE
   <  SHARE  <  SHARE ROW EXCLUSIVE  <  EXCLUSIVE  <  ACCESS EXCLUSIVE
```

- `SELECT` takes `ACCESS SHARE`.
- `INSERT/UPDATE/DELETE` take `ROW EXCLUSIVE`.
- **Reads and writes continue concurrently** as long as the DDL holds
  `≤ SHARE UPDATE EXCLUSIVE`. That is the "online" threshold.
- `ACCESS EXCLUSIVE` blocks **everything**, including reads.

### Comparison with MySQL / InnoDB

The PostgreSQL lock-mode → MySQL 8.0 (MDL + InnoDB) mapping, the `ALGORITHM=`/`LOCK=` contrast,
and the brief-exclusive-lock parallel live in the dedicated comparison doc:
[mysql-vs-postgresql.md § Lock model comparison](mysql-vs-postgresql.md#lock-model-comparison).

## Why DDL is dangerous: the lock queue

This is covered in the comparison reference:
[mysql-vs-postgresql.md § Why DDL is dangerous: the lock queue](mysql-vs-postgresql.md#why-ddl-is-dangerous-the-lock-queue).
It explains the three-step lock-queue pile-up, why the DDL (not the long query) is the
catalyst, how long the impact lasts, the mitigations the engine relies on, and why MySQL has
the same dynamic via metadata locks. Read it first if any of that is unfamiliar.

## Column operations

| Operation | Lock held | Table rewrite | Concurrent DML | Needs copy-and-swap? | Notes |
| --- | --- | --- | --- | --- | --- |
| `ADD COLUMN` (no default / nullable) | ACCESS EXCLUSIVE (brief) | No | Yes (after lock) | ❌ No | Metadata only |
| `ADD COLUMN ... DEFAULT <constant>` | ACCESS EXCLUSIVE (brief) | **No** (PG 11+) | Yes | ❌ No | "Fast default" stored in catalog; pre-PG11 this rewrote |
| `ADD COLUMN ... DEFAULT <stable expression>` (e.g. `now()`, `CURRENT_TIMESTAMP`, `current_user`) | ACCESS EXCLUSIVE (brief) | **No** (PG 11+) | Yes | ❌ No | Evaluated once and stored in the catalog like a constant; every existing row reads the same value |
| `ADD COLUMN ... DEFAULT <volatile>` (e.g. `random()`, `gen_random_uuid()`, `clock_timestamp()`), identity, `serial` | ACCESS EXCLUSIVE | **Yes** (full rewrite) | No | ✅ **Yes** | The expensive case |
| `ADD COLUMN` of a domain type with a `CHECK` or `NOT NULL`, with or without a default | ACCESS EXCLUSIVE | **Yes** (full rewrite) | No | ✅ **Yes** | Every row is checked against the domain, even when the default is a constant |
| `ADD COLUMN ... GENERATED ALWAYS AS (...) STORED` | ACCESS EXCLUSIVE | Yes | No | ✅ **Yes** | Values must be computed |
| `ADD COLUMN ... UNIQUE` / `PRIMARY KEY` / `REFERENCES` / `CHECK` (inline constraint) | ACCESS EXCLUSIVE + index build or validation | No | No | ➖ Native pattern | Same work as the `ADD CONSTRAINT` form, under the `ADD COLUMN` lock — split: add the column first, then build the constraint online (`CONCURRENTLY` + `USING INDEX`, or `NOT VALID` + `VALIDATE`). pg-sprite constructs the split for inline `CHECK`s, adding the column and each check `NOT VALID` in one statement ([safer-sequences.md](safer-sequences.md#the-substitutions-the-planner-makes-today)); inline `UNIQUE` / `PRIMARY KEY` / `REFERENCES` are left to the operator |
| `DROP COLUMN` | ACCESS EXCLUSIVE (brief) | No | Yes | ❌ No | Metadata only; disk space reclaimed lazily by VACUUM |
| `ALTER COLUMN TYPE` — binary-coercible (`varchar(50)→varchar(100)`, `varchar→text`, `numeric(10,2)→numeric(12,2)`, `timestamp(3)→timestamp(6)`, `varbit(8)→varbit(16)`, `cidr→inet`, `timestamp→timestamptz` in a UTC session on a column no index or foreign key reads) | ACCESS EXCLUSIVE (brief) | **No** | No (brief) | ❌ No | No scan when binary-coercible and no length restriction is added |
| `ALTER COLUMN TYPE` — general (`int→bigint`, `text→jsonb`, `timestamp→timestamptz` outside UTC, or on a column an index or foreign key reads) | ACCESS EXCLUSIVE | **Yes** (rewrite + reindex + revalidate FKs) | No | ✅ **Yes** | The classic "needs a tool" case |
| `ALTER COLUMN SET DEFAULT` / `DROP DEFAULT` | ACCESS EXCLUSIVE (brief) | No | Yes | ❌ No | Metadata only |
| `ALTER COLUMN SET NOT NULL` | ACCESS EXCLUSIVE | No, but **full scan** | No | ➖ Native pattern | Use `NOT VALID` `CHECK` + `VALIDATE` (PG 12+) to skip the blocking scan |
| `ALTER COLUMN DROP NOT NULL` | ACCESS EXCLUSIVE (brief) | No | Yes | ❌ No | Metadata only |
| `RENAME COLUMN` | ACCESS EXCLUSIVE (brief) | No | Yes | ❌ No | Metadata only |
| `ALTER COLUMN SET STATISTICS` / `SET STORAGE` / `SET (n_distinct=...)` | SHARE UPDATE EXCLUSIVE / ACCESS EXCLUSIVE | No | varies | ❌ No | Metadata only |

**Legend for "Needs copy-and-swap?":** 
- ✅ **Yes** = genuine table rewrite with no native
online path, so the heavy **shadow-copy + atomic cutover** path is required · 
- ➖ Native pattern = no copy-and-swap needed; a safe native sequence does it (`CONCURRENTLY` /
`NOT VALID`+`VALIDATE` / `USING INDEX` / fast-default)
- ❌ No = metadata-only or already online, just guard with `lock_timeout`.

> **`Needs copy-and-swap? = No` does not mean "don't use the engine".** The engine still
> helps on the ➖ and ❌ rows — it classifies the change and shows the correct *native*
> sequence, and `migrate` executes it under bounded lock and statement timeouts. Only the
> ✅ rows force a full copy.

> GitHub-rendered markdown tables are not interactively sortable (no client-side JS). The
> two collapsible views below are the same column operations **pre-sorted** by `Table
> rewrite` and by `Concurrent DML`. The `↓` marks the column each view is sorted on.

<details>
<summary><b>Sorted by Table rewrite</b> (No → No (full scan) → Yes)</summary>

| Operation | Table rewrite ↓ | Concurrent DML | Needs copy-and-swap? | Lock held |
| --- | --- | --- | --- | --- |
| `ADD COLUMN` (no default / nullable) | No | Yes | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ADD COLUMN ... DEFAULT <constant>` | No (PG 11+) | Yes | ❌ No | ACCESS EXCLUSIVE (brief) |
| `DROP COLUMN` | No | Yes | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ALTER COLUMN SET DEFAULT` / `DROP DEFAULT` | No | Yes | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ALTER COLUMN DROP NOT NULL` | No | Yes | ❌ No | ACCESS EXCLUSIVE (brief) |
| `RENAME COLUMN` | No | Yes | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ALTER COLUMN SET STATISTICS` / `SET STORAGE` / `SET (n_distinct=...)` | No | varies | ❌ No | SHARE UPDATE EXCLUSIVE / ACCESS EXCLUSIVE |
| `ALTER COLUMN TYPE` — binary-coercible | No | No (brief) | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ALTER COLUMN SET NOT NULL` | No, but full scan | No | ➖ Native pattern | ACCESS EXCLUSIVE |
| `ADD COLUMN ...` (inline constraint) | No, but index build / validation | No | ➖ Native pattern | ACCESS EXCLUSIVE |
| `ADD COLUMN ... DEFAULT <volatile>` | Yes | No | ✅ **Yes** | ACCESS EXCLUSIVE |
| `ADD COLUMN ... GENERATED ALWAYS AS (...) STORED` | Yes | No | ✅ **Yes** | ACCESS EXCLUSIVE |
| `ALTER COLUMN TYPE` — general | Yes | No | ✅ **Yes** | ACCESS EXCLUSIVE |

</details>

<details>
<summary><b>Sorted by Concurrent DML</b> (Yes → varies → No)</summary>

| Operation | Concurrent DML ↓ | Table rewrite | Needs copy-and-swap? | Lock held |
| --- | --- | --- | --- | --- |
| `ADD COLUMN` (no default / nullable) | Yes | No | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ADD COLUMN ... DEFAULT <constant>` | Yes | No (PG 11+) | ❌ No | ACCESS EXCLUSIVE (brief) |
| `DROP COLUMN` | Yes | No | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ALTER COLUMN SET DEFAULT` / `DROP DEFAULT` | Yes | No | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ALTER COLUMN DROP NOT NULL` | Yes | No | ❌ No | ACCESS EXCLUSIVE (brief) |
| `RENAME COLUMN` | Yes | No | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ALTER COLUMN SET STATISTICS` / `SET STORAGE` / `SET (n_distinct=...)` | varies | No | ❌ No | SHARE UPDATE EXCLUSIVE / ACCESS EXCLUSIVE |
| `ALTER COLUMN TYPE` — binary-coercible | No (brief) | No | ❌ No | ACCESS EXCLUSIVE (brief) |
| `ALTER COLUMN SET NOT NULL` | No | No, but full scan | ➖ Native pattern | ACCESS EXCLUSIVE |
| `ADD COLUMN ...` (inline constraint) | No | No, but index build / validation | ➖ Native pattern | ACCESS EXCLUSIVE |
| `ADD COLUMN ... DEFAULT <volatile>` | No | Yes | ✅ **Yes** | ACCESS EXCLUSIVE |
| `ADD COLUMN ... GENERATED ALWAYS AS (...) STORED` | No | Yes | ✅ **Yes** | ACCESS EXCLUSIVE |
| `ALTER COLUMN TYPE` — general | No | Yes | ✅ **Yes** | ACCESS EXCLUSIVE |

</details>

### Safe pattern: `SET NOT NULL` without a blocking scan (PG 12+)

```sql
-- 1. brief lock, no scan
ALTER TABLE t ADD CONSTRAINT t_col_nn CHECK (col IS NOT NULL) NOT VALID;
-- 2. SHARE UPDATE EXCLUSIVE, scans but allows reads+writes
ALTER TABLE t VALIDATE CONSTRAINT t_col_nn;
-- 3. now this is cheap (PG recognises the validated CHECK)
ALTER TABLE t ALTER COLUMN col SET NOT NULL;
ALTER TABLE t DROP CONSTRAINT t_col_nn;  -- optional cleanup
```

## Index operations

Index operations never rewrite the **heap** (the table's row data); their cost is an index
build / rebuild and the table scan(s) it requires. The "Table rewrite" column is therefore
uniformly "No" — included for consistency with the other tables.

| Operation | Lock held | Table rewrite | Concurrent DML | Needs copy-and-swap? | Notes |
| --- | --- | --- | --- | --- | --- |
| `CREATE INDEX` | SHARE (blocks writes) | No (builds index) | **No** | ➖ Use `CONCURRENTLY` | Do not use on hot tables |
| `CREATE INDEX CONCURRENTLY` | SHARE UPDATE EXCLUSIVE | No (builds index) | **Yes** | ❌ No | Two table scans; slower; **not transactional** — a failure can leave an `INVALID` index that must be dropped and rebuilt |
| `DROP INDEX` | ACCESS EXCLUSIVE (brief) | No | No | ➖ Use `CONCURRENTLY` | |
| `DROP INDEX CONCURRENTLY` | SHARE UPDATE EXCLUSIVE | No | Yes | ❌ No | PG 9.2+ |
| `REINDEX INDEX` | ACCESS EXCLUSIVE | No (rebuilds index) | No | ➖ Use `CONCURRENTLY` | |
| `REINDEX INDEX CONCURRENTLY` | SHARE UPDATE EXCLUSIVE | No (rebuilds index) | Yes | ❌ No | PG 12+ |
| `ALTER INDEX ... RENAME` | SHARE UPDATE EXCLUSIVE | No | Yes | ❌ No | Renaming an index that backs a primary-key, unique, or exclusion constraint also renames the constraint. On a table name, `ALTER INDEX ... RENAME` renames the table |

## Constraint operations

Constraint operations never rewrite the **heap** either; the heavy cost is the **validation
scan** (or, for a directly-added PK/UNIQUE, an index build). "Table rewrite" is therefore
uniformly "No"; the "Validation scan" column captures the part that actually costs time.

| Operation | Lock held | Table rewrite | Validation scan | Concurrent DML | Needs copy-and-swap? | Notes |
| --- | --- | --- | --- | --- | --- | --- |
| `ADD PRIMARY KEY` / `ADD UNIQUE` (direct) | ACCESS EXCLUSIVE | No | Index build (blocks) | No | ➖ Use `USING INDEX` | Avoid; build the index concurrently first |
| `ADD PRIMARY KEY / UNIQUE USING INDEX <idx>` | ACCESS EXCLUSIVE (brief) | No | No | No (brief) | ❌ No | Pattern: `CREATE UNIQUE INDEX CONCURRENTLY` then attach |
| `ADD CHECK` / `ADD FOREIGN KEY` (default) | ACCESS EXCLUSIVE | No | **Full scan (blocks)** | No | ➖ Use `NOT VALID` | Blocks for the whole scan |
| `ADD CHECK / FOREIGN KEY ... NOT VALID` | ACCESS EXCLUSIVE (brief) | No | No | Yes | ❌ No | First step of the safe pattern |
| `VALIDATE CONSTRAINT` | SHARE UPDATE EXCLUSIVE | No | Scan (non-blocking) | **Yes** | ❌ No | Safe second step |
| `DROP CONSTRAINT` | ACCESS EXCLUSIVE (brief) | No | No | Yes | ❌ No | |

### Safe pattern: add a foreign key / check without a blocking scan

```sql
ALTER TABLE child ADD CONSTRAINT fk FOREIGN KEY (pid) REFERENCES parent (id) NOT VALID;  -- brief lock
ALTER TABLE child VALIDATE CONSTRAINT fk;  -- SHARE UPDATE EXCLUSIVE, online
```

Each statement must commit on its own. A lock is held until its transaction ends,
so a `VALIDATE` in the same transaction block as the `ADD`, or in the same `ALTER
TABLE` statement, scans every row under the `ADD`'s lock instead. `lint` flags the
block form as [`validate-in-transaction`](#validate-in-transaction), and the planner
refuses the one-statement form until it is split.

### Safe pattern: add a primary key / unique constraint online

```sql
CREATE UNIQUE INDEX CONCURRENTLY t_pkey ON t (id);   -- online build
ALTER TABLE t ADD CONSTRAINT t_pkey PRIMARY KEY USING INDEX t_pkey;  -- brief lock
```

## Table / partition operations

| Operation | Lock held | Table rewrite | Concurrent DML | Needs copy-and-swap? | Notes |
| --- | --- | --- | --- | --- | --- |
| `RENAME TABLE` | ACCESS EXCLUSIVE (brief) | No | Yes | ❌ No | Metadata only — basis for cutover swap |
| `SET SCHEMA` | ACCESS EXCLUSIVE (brief) | No | Yes | ❌ No | |
| `SET TABLESPACE` | ACCESS EXCLUSIVE | **Yes** (moves heap) | No | ✅ **Yes** (repack-style) | Rewrite/move; use a repack-style copy instead |
| `SET TABLESPACE` on a **partitioned parent** | ACCESS EXCLUSIVE on **parent** (brief) | No | Blocked on parent while held | ❌ No | The parent has no heap: sets the default tablespace for partitions created later and moves no existing partition or index. [`metadata-only`](#metadata-only) |
| `SET (fillfactor=...)` and most reloptions | SHARE UPDATE EXCLUSIVE | No | Yes | ❌ No | Applies to new rows |
| `CLUSTER` / `VACUUM FULL` | ACCESS EXCLUSIVE | **Yes** (full rewrite) | No | ✅ **Yes** (`pg_repack`) | Use `pg_repack` |
| `CREATE TABLE ... PARTITION OF` | ACCESS EXCLUSIVE on **parent** (brief) | No | Blocked on parent while held | ❌ No | Brief unless the parent has a `DEFAULT` partition, which it scans while it holds the parent; it also queues behind long-running queries and then blocks every reader of the parent. With a `DEFAULT` partition, create the table on its own and [attach it](#safe-pattern-attach-a-partition-without-a-scan-or-an-index-build) instead. `pg-sprite migrate --alter` runs a bare, schema-qualified `CREATE TABLE ... PARTITION OF ... FOR VALUES` that way, without locking the parent against reads or writes, on a parent with no `DEFAULT` partition |
| `ATTACH PARTITION` | SHARE UPDATE EXCLUSIVE on parent; ACCESS EXCLUSIVE on the attached table and on the `DEFAULT` partition, which are scanned unless proven | No | Yes on the parent; blocked on the attached table and `DEFAULT` while held | ➖ Native pattern | [Prove the bound on both tables and build the parent's indexes first](#safe-pattern-attach-a-partition-without-a-scan-or-an-index-build); `migrate --alter` does this itself unless the parent has a `DEFAULT` partition or a bound, index, or key it cannot prove or give ([refusals](capabilities.md#partitioned-tables)) |
| `DETACH PARTITION` | ACCESS EXCLUSIVE on parent and partition | No | No | ➖ Use `CONCURRENTLY` | The only detach when the parent has a `DEFAULT` partition |
| `DETACH PARTITION CONCURRENTLY` | SHARE UPDATE EXCLUSIVE on parent and partition, then ACCESS EXCLUSIVE on the partition alone | No | Yes | ❌ No | PG 14+; two transactions, never in a transaction block; refused when the parent has a `DEFAULT` partition. Between them it waits for every transaction that could still see the partition through the parent (a lock wait, so `lock_timeout` cancels it), and rows routed into the partition's range fail meanwhile; an interrupted run leaves the partition detach-pending until `DETACH PARTITION ... FINALIZE` |

### Safe pattern: attach a partition without a scan or an index build

pg-sprite runs this pattern for you: `migrate --alter` takes a lone
`ALTER TABLE schema.parent ATTACH PARTITION table FOR VALUES ...` and runs it as the
online attach, which reads the parent from the catalog and, while writes continue, gives
the table a validated `CHECK` proving the bound, the parent's `CHECK` constraints and
`NOT NULL`s, the parent's indexes built concurrently (a unique one backing its constraint
through `USING INDEX`), and the parent's foreign keys, validated. It then attaches in one
brief transaction that scans and builds nothing, and drops its proof `CHECK`. Each step
commits on its own, and running the same statement again resumes. The refusals and failure
codes are in [capabilities.md](capabilities.md#partitioned-tables), and what `--dry-run`
shows is the [`online-attach` execution contract](plan-report.md#execution-contracts-execution-safer_sql_execution).
It takes `ATTACH PARTITION table DEFAULT` the same way, proving instead that the table holds
no row of another partition's bound ([by hand](#attaching-a-table-as-the-default-partition)).
It refuses a parent that has a `DEFAULT` partition unless the caller accepts its write window, a bound it cannot prove with a `CHECK`
(such as a partition key of a composite type or under a nondeterministic collation), and a parent index, key, or foreign key
it cannot give the table (such as an `EXCLUDE` constraint or a `DEFERRABLE` key, refused
before the table is given anything); for
those the manual steps below remain the
online path, where you write the proof yourself
([limitations](limitations.md#boundaries-at-a-glance)).
The rest of this section explains what the attach proves and how to do it by hand.

`ATTACH PARTITION` does up to four pieces of work, and skips each one only when something
already proves it is unnecessary:

| Work | Skipped when | Runs under |
| --- | --- | --- |
| Scan the attached table, to prove every row fits the new bound | A validated `CHECK` on the attached table implies the bound | ACCESS EXCLUSIVE on the attached table |
| Scan the `DEFAULT` partition, to prove none of its rows belongs in the new bound | The parent has no `DEFAULT` partition, or a validated `CHECK` on it excludes the bound | ACCESS EXCLUSIVE on the `DEFAULT` partition |
| Build each of the parent's indexes on the attached table | The attached table already has an index equivalent to the parent's (see below). For the parent's primary key or unique constraint, the matching index must also back a constraint (`ADD CONSTRAINT … USING INDEX`): a bare unique index is left alone and a new one is built | ACCESS EXCLUSIVE on the attached table |
| Create each of the parent's foreign keys on the attached table, checking every row against the referenced table | The attached table already has a validated foreign key of the same definition (columns, referenced table and columns, `MATCH`, actions, deferrability), under any name | ACCESS EXCLUSIVE on the attached table |

Skipping the last one is not free on the referenced table: to adopt the attached table's
foreign key, the attach drops that key's own triggers on the referenced table, which takes
`ACCESS EXCLUSIVE` on it, and on every partition of it when it is partitioned, for the rest
of the attach's transaction (PostgreSQL 14 locks the root of a partitioned referenced table
only `SHARE ROW EXCLUSIVE`, and from 14.18 takes `ACCESS EXCLUSIVE` on its leaf partitions
alone). Creating the foreign key instead
takes only `SHARE ROW EXCLUSIVE` there, but scans the attached table. pg-sprite's online
attach therefore waits, outside the lock queue, for readers as well as writers of each
referenced table to finish before it attaches, as it does for the attached table; on
PostgreSQL 14, for writers alone on a partitioned referenced table itself, and for readers
and writers of every partition below it. Before 14.18, and on a partitioned partition in
between, PostgreSQL 14 locks those partitions only against writers, so there the wait is
longer than the server needs, never shorter. A `migrate` run reaches this wait for a plain
table to attach, which its foreign key step gives the key to a partitioned table; a table to
attach that is itself partitioned is refused at that step (`partitioned-foreign-key-referenced-table`)
and never reaches it. A
PostgreSQL 18 `NOT ENFORCED` foreign key has no triggers to drop, and the attach locks its
referenced table only against writers, so a table that only such keys reference has only
its writers waited for.

The attach also refuses, outright, a table that lacks one of the parent's `CHECK` constraints
under the same name and validated, or that allows NULL in a column the parent declares
`NOT NULL`. `LIKE` copies `NOT NULL` but copies the `CHECK`s only with `INCLUDING CONSTRAINTS`;
on a table that already holds rows, add each `CHECK` `NOT VALID` and `VALIDATE` it, as in step 3.

Do all four ahead of time, online, and the attach changes only the catalog. For a parent
`events`, range-partitioned on `created_at`, with primary key `(id, created_at)`, an index on
`kind`, and a `DEFAULT` partition `events_default`:

```sql
-- 1. Build and load the new table while it is not yet a partition. It carries the
--    parent's CHECKs, under their names, and its NOT NULLs from the start.
CREATE TABLE events_2027_01 (LIKE events INCLUDING DEFAULTS INCLUDING CONSTRAINTS);

-- 2. The parent's indexes, built online. The unique one backs a constraint.
CREATE UNIQUE INDEX CONCURRENTLY events_2027_01_pkey ON events_2027_01 (id, created_at);
ALTER TABLE events_2027_01 ADD CONSTRAINT events_2027_01_pkey
    PRIMARY KEY USING INDEX events_2027_01_pkey;
CREATE INDEX CONCURRENTLY events_2027_01_kind_idx ON events_2027_01 (kind);

-- 3. Prove the bound on the new table.
ALTER TABLE events_2027_01 ADD CONSTRAINT events_2027_01_bound
    CHECK (created_at >= '2027-01-01' AND created_at < '2027-02-01') NOT VALID;
ALTER TABLE events_2027_01 VALIDATE CONSTRAINT events_2027_01_bound;

-- 4. Prove the DEFAULT partition holds no row in the bound (only when the parent has one).
ALTER TABLE events_default ADD CONSTRAINT events_default_not_2027_01
    CHECK (NOT (created_at >= '2027-01-01' AND created_at < '2027-02-01')) NOT VALID;
ALTER TABLE events_default VALIDATE CONSTRAINT events_default_not_2027_01;

-- 5. Attach: catalog only.
ALTER TABLE events ATTACH PARTITION events_2027_01
    FOR VALUES FROM ('2027-01-01') TO ('2027-02-01');

-- 6. Optional: drop the proofs, which are redundant once attached.
ALTER TABLE events_2027_01 DROP CONSTRAINT events_2027_01_bound;
ALTER TABLE events_default DROP CONSTRAINT events_default_not_2027_01;
```

- Under a parent that is itself a partition, the server proves the new partition's bound
  ANDed with the parent's own partition constraint, its bound and every ancestor's, so
  step 3's `CHECK` must imply both, or the attach scans the table. AND in each ancestor's
  bound written as a `CHECK` the way step 3 writes the new one, comparing under the
  ancestor key's collation where it names one: the text `pg_get_partition_constraintdef`
  prints for the parent drops an ancestor key's collation, so a `CHECK` copied from it
  compares under the column's own and proves nothing. Step 4's `CHECK` on the parent's
  `DEFAULT` partition stays the `NOT` of the new bound alone.
- Each statement commits on its own. Step 4's `ADD … NOT VALID` takes a brief ACCESS
  EXCLUSIVE on the `DEFAULT` partition; its `VALIDATE` scans it under SHARE UPDATE
  EXCLUSIVE, so reads and writes continue.
- From step 4's `ADD` until step 5 commits, a row written through `events` for the new
  range routes to `events_default` and fails its `CHECK`, and step 4's `VALIDATE` fails if
  `events_default` already holds a row in the range. The recipe is for a range nobody writes
  to yet, such as next month's partition.
- For a live range, moving its rows out of `events_default` before step 4 is not enough
  while writers stay active: a row written for the range after the move and before the
  `ADD` lands in `events_default`, and the `VALIDATE` fails. Pause writes for the range
  first, or run step 4's `ADD … NOT VALID` before the move. From the `ADD` on, inserts for
  the range and updates to its rows still in `events_default` fail until the attach. Then
  move the rows in one statement and run the `VALIDATE`:

  ```sql
  WITH moved AS (
      DELETE FROM events_default
      WHERE created_at >= '2027-01-01' AND created_at < '2027-02-01'
      RETURNING *)
  INSERT INTO events_2027_01 SELECT * FROM moved;
  ```
- The attach adopts an index only when it is equivalent to the parent's: the same columns
  in the same order, operator classes, collations, predicate, `INCLUDE` columns, access
  method, and uniqueness. A near miss is left in place as an extra index and a new one is
  built under the attach's lock. Before attaching, compare `pg_get_indexdef` of each of the
  new table's indexes with the parent's.
- When the parent has foreign keys, give the new table each of them before step 5, for a
  parent foreign key `(account_id) REFERENCES accounts (id)`:

  ```sql
  ALTER TABLE events_2027_01 ADD CONSTRAINT events_2027_01_account_fk
      FOREIGN KEY (account_id) REFERENCES accounts (id) NOT VALID;
  ALTER TABLE events_2027_01 VALIDATE CONSTRAINT events_2027_01_account_fk;
  ```

  The `ADD` takes a brief SHARE ROW EXCLUSIVE on both tables; the `VALIDATE` scans the new
  table under SHARE UPDATE EXCLUSIVE. A validated foreign key of the same definition the
  table already has, under any name, is adopted as it stands. On PostgreSQL 18 a `NOT VALID`
  foreign key of the parent is still validated for a new partition, and a `NOT ENFORCED` one
  is cloned without a scan.
- A partition key column that allows nulls must be proven non-null too: the partition
  constraint includes `IS NOT NULL` on the key. Add `created_at IS NOT NULL AND` to the
  step 3 `CHECK`, or the attach scans the new table anyway.
- The attach itself still takes ACCESS EXCLUSIVE on the new table and on the `DEFAULT`
  partition, and SHARE UPDATE EXCLUSIVE on the parent. It queues behind any long-running
  query on `events_default`, and while it waits, new queries that reach `events_default`
  queue behind it. Run it under a short `lock_timeout`.

On PostgreSQL 14 to 18, with 400,000 rows in the new table and 100,000 in the `DEFAULT`
partition, the attach took about 1 ms, and at `client_min_messages = debug1` the server
reported both scans skipped (`partition constraint for table … is implied by existing
constraints`, `updated partition constraint for default partition … is implied by existing
constraints`), with the new table's indexes adopted unchanged. Leaving out step 4 made it
log `verifying table "events_default"`; leaving out the `USING INDEX` constraint in step 2
made it build a second unique index on the new table under its ACCESS EXCLUSIVE lock (50 to
100 ms here, growing with the table).

#### Attaching a table as the `DEFAULT` partition

`ALTER TABLE events ATTACH PARTITION events_default DEFAULT` scans `events_default` under
ACCESS EXCLUSIVE to prove it holds no row that belongs to another partition, unless a
validated `CHECK` excludes every other partition's bound. `migrate --alter` runs it online
the same way it runs a `FOR VALUES` attach. By hand, with `events` holding `events_2026`
and `events_2027`, give the table the parent's indexes, keys, and foreign keys as in steps 1
and 2 and the notes above, then:

```sql
-- Prove the table holds no row of another partition's bound. A row whose key is NULL
-- belongs in the DEFAULT partition, so the IS NOT NULL keeps it allowed.
ALTER TABLE events_default ADD CONSTRAINT events_default_not_partitioned
    CHECK (NOT (created_at IS NOT NULL AND (
        (created_at >= '2026-01-01 00:00:00+00' AND created_at < '2027-01-01 00:00:00+00')
     OR (created_at >= '2027-01-01 00:00:00+00' AND created_at < '2028-01-01 00:00:00+00'))))
    NOT VALID;
ALTER TABLE events_default VALIDATE CONSTRAINT events_default_not_partitioned;

-- Attach: catalog only.
ALTER TABLE events ATTACH PARTITION events_default DEFAULT;

-- Optional: drop the proof, which the partition's own bound now enforces.
ALTER TABLE events_default DROP CONSTRAINT events_default_not_partitioned;
```

- The `VALIDATE` fails if a row of `events_default` belongs to `events_2026` or
  `events_2027`; move those rows into their partitions first. No other partition is scanned
  or locked beyond the parent's SHARE UPDATE EXCLUSIVE, and nothing refuses writes to the
  parent meanwhile.
- The `CHECK` must list every partition of the parent when the attach runs. A partition
  created or attached after the `VALIDATE` leaves the `CHECK` short of the new bound, and the
  attach falls back to the scan under ACCESS EXCLUSIVE; `migrate --alter` reads the parent's
  partitions again under its lock and stops instead, and the rerun proves them again.
- On PostgreSQL 16, with 1,000 rows and one `NULL` key in `events_default`, the attach
  reported `partition constraint for table "events_default" is implied by existing
  constraints` at `client_min_messages = debug1`.

## The headline takeaway (what the engine must cover)

The operations that genuinely need a **log-based copy-and-swap** (shadow-table copy + atomic
cutover) are the **table-rewrite** ones, because PostgreSQL cannot do them online natively:

- general `ALTER COLUMN TYPE` (`int→bigint`, `text→jsonb`, etc.)
- `ADD COLUMN` with a **volatile** default
- adding a `STORED` generated column
- column reordering / table repack (bloat removal)
- changing a column to/from `NOT NULL` on very large tables where even the scan is too long

**Everything else can be done natively-safe** with PostgreSQL's own
`CONCURRENTLY` / `NOT VALID`+`VALIDATE` / fast-default / `USING INDEX` patterns. By the
[*classify-before-copy* principle](design-principles.md#classify-first-leverage-native-postgresql),
the plan **detects those and routes them to native DDL** instead of a copy, and `migrate`
executes the routed sequence — the same bypass Spirit applies when it attempts `INSTANT`/`INPLACE`
before falling back to a table copy. A shadow-table copy is the last resort, used only when no
native online path exists.

## Aurora PostgreSQL specifics

- **Lock behaviour is identical** to community PostgreSQL — Aurora uses the same query
  engine; only storage/replication differs.
- **Reader instances** serve `ACCESS EXCLUSIVE`-blocked reads from the same WAL stream, so
  a blocking DDL on the writer still stalls readers of that table.
- **`CREATE INDEX CONCURRENTLY` interacts with long-running reader transactions**: it waits
  for transactions that can see the table to finish, including on Aurora replicas. A
  long analytics query on a reader can stall a concurrent index build on the writer.
- For the engine's CDC path, Aurora supports **logical replication / logical decoding**, but
  it must be enabled via the `rds.logical_replication=1` cluster parameter (static →
  requires a reboot) which sets `wal_level=logical`. See
  [low-level-design.md](low-level-design.md).

## Dry-run diagnostic codes

`pg-sprite migrate --dry-run` renders each finding as a compiler-style diagnostic —
`severity[code]: message` — and links every code to its anchor below; `lint` reports
the same codes in the conventional `file:line:column: severity: code` shape. The
codes are the same typed values the `--json` report carries, so automation can gate
on them without parsing prose. The dry-run exit code is part of the contract:
**0** when every statement is executable, **2** (the refusal exit code) when any
statement would be refused — or when the target table does not exist, because a
plan classified from zero facts must not read as green. The exit code answers
*should this proceed*; the report answers *why not* — exit 2 covers every
refusal cause (no safe path, backend unavailable, target facts, missing
table), so automation that needs the cause reads the typed `reason` and
disposition from the `--json` report. A destructive change (`DROP COLUMN`,
`DROP CONSTRAINT`, `DROP NOT NULL`) is one of those refusals: `migrate` and its
dry run refuse it with `destructive-change` (exit 2) until `--allow-destructive`
names the table, and the acknowledged plan still marks it
`.statements[].destructive` in the JSON report. A real run adds the two codes that need something to have executed —
**1** when execution failed (a dry run exits 1 only for an operational error
such as an unreachable database, because it executes nothing) and **3** when
the operator explicitly accepted a blocking form and it committed without an
online-safety guarantee; the full ladder is in
[cli-output-examples.md](cli-output-examples.md#exit-codes).

### `metadata-only`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| runs as written | at most a short `ACCESS EXCLUSIVE` (see table below) | none | 0 |

The operation is a brief catalog-only change: it takes at most a short
`ACCESS EXCLUSIVE` lock but does not scan or rewrite the table. Safe to run as
written on any table size, provided the lock can be acquired promptly
(pg-sprite runs every session under a bounded `lock_timeout`).

Every executable build on a table that does not exist yet — the `diff`
greenfield case — classifies here too, including index builds that would be
[`safer-idiom`](#safer-idiom) on a live table: each create step commits in its
own transaction under the brief `lock_timeout` / `statement_timeout` budget,
so `CREATE TABLE` is visible before its indexes build and a concurrent writer
that already knows the name makes the step fail fast rather than block. The
classification is `metadata-only` because the cost is bounded by that budget
on a table born in the run, so the create path runs the statement as written.

`ACCESS EXCLUSIVE` is the bucket's worst case, not its uniform cost — several
forms take only `SHARE UPDATE EXCLUSIVE`, which does not block reads or
writes, only competing DDL and vacuum:

| Operation | Lock actually taken |
|---|---|
| `ADD COLUMN` (plain), `DROP COLUMN`, `SET DEFAULT` / `DROP DEFAULT`, `DROP NOT NULL`, `SET SCHEMA`, `DROP CONSTRAINT` | brief `ACCESS EXCLUSIVE` |
| `SET TABLESPACE` on a partitioned parent — sets the default for partitions created later; no existing partition moves | brief `ACCESS EXCLUSIVE` on the parent alone |
| `ALTER INDEX ... RENAME`, `SET STATISTICS`, `SET (attribute_option)`, `SET (storage_parameter)` | `SHARE UPDATE EXCLUSIVE` — reads and writes proceed |
| `CREATE TABLE` (standalone, not a partition) | no lock on any existing relation |

### `online-idiom`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| runs as written | never held for the duration of a scan against readers or writers (see table below) | per operation (see table below) | 0 |

The submitted form is already PostgreSQL's safe online idiom (for example
`CREATE INDEX CONCURRENTLY` or `ADD CONSTRAINT ... NOT VALID`). It runs as
written and does not block the table while it runs.

`VALIDATE CONSTRAINT` is the idiom only in a statement of its own, or beside other
operations that take `SHARE UPDATE EXCLUSIVE` alone: another `VALIDATE`, `SET
STATISTICS`, a column's `SET` / `RESET` options, and every table storage parameter
except `user_catalog_table`. One `ALTER TABLE` holds the strongest lock any of its
operations needs for the whole statement, so a `VALIDATE` beside any other operation,
`SET STORAGE` included, scans under that lock. The planner classifies it as [`safer-idiom`](#safer-idiom), and the statement
is refused with [`rewrite-required`](#rewrite-required) and the advice to submit each
operation as its own statement.

The bucket is not uniform: the concurrent builds and `VALIDATE` hold only
`SHARE UPDATE EXCLUSIVE` while they work, and the `NOT VALID` / `USING INDEX`
forms take a stronger lock but only for a brief catalog change with no scan:

| Operation | Lock actually taken | Scan |
|---|---|---|
| `CREATE INDEX CONCURRENTLY`, `DROP INDEX CONCURRENTLY`, `REINDEX CONCURRENTLY`, `DETACH PARTITION CONCURRENTLY` | `SHARE UPDATE EXCLUSIVE` — reads and writes proceed | non-blocking index build / drop |
| `VALIDATE CONSTRAINT` | `SHARE UPDATE EXCLUSIVE` (foreign-key validation also takes `ROW SHARE` on the referenced table) | full validation scan, non-blocking |
| `ADD CONSTRAINT ... NOT VALID` | brief `ACCESS EXCLUSIVE` for `CHECK`; a foreign key takes `SHARE ROW EXCLUSIVE` on both tables | none — validation is deferred |
| `ADD CONSTRAINT ... USING INDEX` | brief `ACCESS EXCLUSIVE` | none — the index already exists |

### `fast-default`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| runs as written | brief `ACCESS EXCLUSIVE` | none — default stored in the catalog | 0 |

`ADD COLUMN ... DEFAULT <non-volatile>` on PostgreSQL 11+ stores the default in
the catalog instead of rewriting the table. Catalog-only; runs as written. A
constant qualifies by its shape; any other expression, such as `now()`,
qualifies only when the engine proved, on an empty temporary table, that
adding the column does not rewrite it.

### `binary-coercible`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| runs as written | brief `ACCESS EXCLUSIVE` | none — column relabeled in place | 0 |

PostgreSQL refuses the statement outright when a view, a row-level security policy, a
trigger's `UPDATE OF` list or `WHEN` condition, a rewrite rule, a publication's column list or row filter, a
`STORED` generated column, or a partition key depends on the altered column. The planner
reads those dependents from the catalog and refuses the change as
[`dependent-view`](#dependent-view), [`dependent-policy`](#dependent-policy),
[`dependent-trigger`](#dependent-trigger), [`dependent-rule`](#dependent-rule),
[`dependent-publication`](#dependent-publication),
[`dependent-generated-column`](#dependent-generated-column), or
[`partition-key`](#partition-key) instead. See
[No rewrite is not no cost](binary-coercible-type-changes.md#no-rewrite-is-not-no-cost).

The type change is binary-coercible (for example `varchar(50)` → `varchar(100)`,
`varchar` → `text`, `timestamp(3)` → `timestamp(6)`, or `cidr` → `inet`), so PostgreSQL relabels the column in place without a
table rewrite. Runs as written. How PostgreSQL decides, which changes only
*look* free (shortening `varchar`, changing `numeric` scale, `char(n)` → `text`),
and the exact rules pg-sprite accepts are in
[binary-coercible-type-changes.md](binary-coercible-type-changes.md).

### `safer-idiom`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| substituted — the online sequence runs instead | brief per-step locks; no whole-operation blocking lock | non-blocking index build or validation scan | 0 |
| refused (`rewrite-required`) — no online sequence could be constructed | would block as written | — | 2 |

The statement reaches a safe end state, but as written it holds a blocking lock
for the whole operation (for example `ADD CONSTRAINT ... UNIQUE`, which builds
the index under `ACCESS EXCLUSIVE`). When pg-sprite can construct the
equivalent online sequence — such as `CREATE UNIQUE INDEX CONCURRENTLY`
followed by `ADD CONSTRAINT ... UNIQUE USING INDEX` — it substitutes it, with
each step committing on its own. The sequence is not transactionally
equivalent to the original statement and must not run inside a transaction
block. When no online sequence can be constructed (for example
`ADD COLUMN ... UNIQUE`, `ATTACH PARTITION`, or `ADD CONSTRAINT ... NOT NULL`),
the classification stays `safer-idiom` but the statement is refused with
[`rewrite-required`](#rewrite-required) and exits 2.

On a table that does not exist yet (the `diff` greenfield case) there is no
live traffic to protect, so the build is reclassified
[`metadata-only`](#metadata-only) and runs as written — the greenfield create
path does not substitute `CONCURRENTLY`.

### `no-online-form`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused `unsupported-partitioned-parent` — runs as written only under `--accept-blocking` | brief `ACCESS EXCLUSIVE` on the partitioned parent and every partition | none | 2 |

The statement blocks as written, and PostgreSQL has no online form of it on
this table, so pg-sprite offers none. Today this is a drop of a partitioned
table's index: `DROP INDEX CONCURRENTLY` refuses that index, so the plan
reports `no-online-form` on the decision in place of
[`safer-idiom`](#safer-idiom) or [`online-idiom`](#online-idiom), with no
`safer_sql`, and the statement's `refusal_cause` is
`parent-concurrent-index-drop`. The plain `DROP INDEX` runs only when the run
accepts the blocking lock ([lock-budgeted passthrough](lock-budgeted-passthrough.md)).

### `app-breaking-rename`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused `rewrite-required` — runs as written only under `--force SCHEMA.TABLE` | brief `ACCESS EXCLUSIVE` (forced run) | none | 2 |

`RENAME COLUMN` / `RENAME TABLE` is a brief catalog change, but every query
still using the old name fails the moment it commits, and no sequence built
from the statement alone can avoid that: the dual-write and the read switch
live in the application. `migrate` refuses the rename with the
`expand-contract-column` (column) or `coordinated-table-rename` (table)
guidance; `--force SCHEMA.TABLE` runs the submitted rename as a blind bounded
attempt, size guard included, for the operator who has coordinated the
deploy.

### `volatile-default`

| Verdict | Lock (as written) | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| routed to the copy-and-swap backend | `ACCESS EXCLUSIVE` for the whole rewrite | full table rewrite | 2 — the engine does not carry this operation yet (refused `backend-unavailable`) |

`ADD COLUMN ... DEFAULT <volatile>` (for example `gen_random_uuid()`,
`clock_timestamp()`, or an identity or `serial` column) must compute the default
per row: a full table rewrite under `ACCESS EXCLUSIVE` that blocks reads and
writes. Routed to the copy-and-swap backend. Before classifying, the engine adds
each column to an empty temporary table inside a rolled-back transaction and
checks whether that table's storage was replaced, so the server, not the
statement's shape, decides: a non-volatile default such as `now()` is stored in
the catalog and runs natively as `fast-default`. A column that rewrites is added
again with its type alone, and carries this reason only when the type adds in
place: when the type rewrites too, the reason is `type-rewrite`. A column the
engine could not prove, because the probe needed a lock another session held, or
for which no proof ran, as in `lint`, is classified by shape as `unverified`: any
default that is not a constant is assumed volatile.

### `generated-stored`

| Verdict | Lock (as written) | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| routed to the copy-and-swap backend | `ACCESS EXCLUSIVE` for the whole rewrite | full table rewrite | 2 — the engine does not carry this operation yet (refused `backend-unavailable`) |

Adding a `GENERATED ... STORED` column computes and stores the value for every
row: a full table rewrite under `ACCESS EXCLUSIVE`. Routed to the copy-and-swap
backend.

### `type-rewrite`

| Verdict | Lock (as written) | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| routed to the copy-and-swap backend | `ACCESS EXCLUSIVE` for the whole rewrite | full table rewrite | 0 (plan disposition `execute`) |

The column type change is not binary-coercible (for example `int` → `bigint`,
`text` → `jsonb`), or carries a `USING` expression, so PostgreSQL would rewrite
the whole table under `ACCESS EXCLUSIVE`. Routed to the copy-and-swap backend,
which executes it when the run opens the preview route with `--copy-and-swap`
(without it, `migrate` refuses `copy-and-swap-refused`, cause
`copy-and-swap-not-enabled`): the changed shape is built as a shadow table, filled in
chunks while writes stream through a replication slot, verified, and swapped in
under the source's name. The route's own preflight can still refuse the run
(`copy-and-swap-refused`) for a table shape or environment it cannot run
against — see [limitations.md](limitations.md). A type change that
moves the column's collation — a target with a `COLLATE` clause, or a column
with a collation of its own retyped without one, which resets it to the new
type's default — carries the same reason even when the type part is a plain
relabel: the heap is not rewritten, but every index on the column is rebuilt
under the same lock, and the native route would run that rebuild as if it were
free. An `ADD COLUMN` of a
domain type with a `CHECK` or `NOT NULL` carries the same reason: PostgreSQL
rewrites the table to check every row against the domain, even when the default
is a constant or one the catalog would store. An added column with a constant
default the engine could not prove carries it too, as `unverified`, since only
its type could rewrite. The backend carries only the retype of a column the
table already has, so an added column with this reason is refused
`backend-unavailable` (exit 2) rather than executed.

### `relocation`

| Verdict | Lock (as written) | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| routed to the copy-and-swap backend | exclusive lock for the whole move | rewrite-scale I/O | 2 — the engine does not carry this operation yet (refused `backend-unavailable`) |

The operation physically moves the table's storage (for example
`SET TABLESPACE`): rewrite-scale I/O under an exclusive lock. Routed to the
copy-and-swap backend. A partitioned parent has no storage to move, so a live
plan classifies `SET TABLESPACE` on one as [`metadata-only`](#metadata-only); a
partition and an ordinary table keep this reason. An offline plan (`lint`,
`suggest`) cannot tell which the table is, so it keeps this reason as
`unverified`.

### `partition-parent-lock`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| runs as written — schedule deliberately | brief `ACCESS EXCLUSIVE` on the partitioned parent | none | 0 |

The operation takes a brief exclusive lock on a partitioned parent, briefly
blocking access to every partition. Flagged so it is scheduled deliberately.

### `replica-identity`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation drops what the table's replica identity index keys on: the index
itself, the constraint that owns it, or one of its key columns, which takes the
index with it. The index is the one `REPLICA IDENTITY USING INDEX` selects, or the
primary key under `REPLICA IDENTITY DEFAULT`. PostgreSQL keeps the setting and
leaves the table with no usable identity, so every `UPDATE` and `DELETE` on it
fails while a publication publishes them. A `DEFAULT` table counts its primary key
only while a publication publishes its updates or deletes, by listing the table, a
partitioned table above it, or its schema, or by publishing all tables; on any
other table the primary key stays free to drop. Move the identity first
(`ALTER TABLE … REPLICA IDENTITY USING INDEX` a unique index the drop leaves in
place, `REPLICA IDENTITY DEFAULT` when a primary key remains, or
`REPLICA IDENTITY FULL`, which logs every column of the old row), then re-plan.
The planner judges this from live facts, so the linter, which has none, never
reports it.

### `dependent-view`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation changes the type of, or drops, a column that a view or materialized
view reads. PostgreSQL refuses both while the view exists, even a type change it
would otherwise relabel without a rewrite, so the statement could only fail. A
type change without `ONLY` reaches the column on every partition and inheritance
child too, so a view on one of them counts. A drop without `ONLY` reaches every
partition, but only the inheritance children that do not declare the column and
inherit it only from tables the drop also reaches: a child that declares the
column, or also inherits it from a table outside the drop, keeps its copy, so a
view on that copy does not count, while a child that inherits it along two paths
from the dropped table loses it, so a view on that copy does. The plan
names each view in `decisions[].dependent_views`, and a refused run's verdict in
`dependent_views`. The refusal names a materialized view by its kind, and its help
gives the manual path the change takes, chosen as for
[`dependent-policy`](#dependent-policy): change the views so they no longer read the
column before a drop, recreate them around a type change PostgreSQL runs in place in
one transaction, or point them at a new column for a type change that rewrites the
table. Recreating a materialized view runs its query to fill it again while that
transaction blocks the table. `CREATE OR REPLACE VIEW` cannot remove or retype a
column, so changing a view, or pointing it at a new column, means dropping and recreating
it in one transaction, and the help says so. PostgreSQL refuses to drop a view another
view reads, so when one view reads another the help gives the order to drop every view
in, the blocking views and the views that read them, deepest first, and says to
recreate them in reverse. A dropped view loses its grants, comment, owner, options such
as `security_barrier`, rules, `INSTEAD OF` triggers and column defaults, and a
materialized view its indexes too, so the help says to recreate them. A rename is not
refused, because a view follows the column. `DROP COLUMN … CASCADE`, which the
server runs by dropping the views with the column, is refused as `cascading-drop`
instead.
The planner reads the views from live facts, so the linter, which has none, never
reports it, and the server's own refusal remains the backstop for a view created
after planning.

### `dependent-policy`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation changes the type of, or drops, a column that a row-level security
policy reads in its `USING` or `WITH CHECK` expression. PostgreSQL refuses both
while the policy exists (`cannot alter type of a column used in a policy
definition`), even a type change it would otherwise relabel without a rewrite, such
as `varchar(36)` → `varchar(64)`, so the statement could only fail. The policy
counts wherever it is defined: a policy on another table whose expression reads the
column through a subquery blocks the change too. The change reaches partitions and
inheritance children the same way as for `dependent-view`. The plan names each
policy as `"policy" ON "schema"."table"` in `decisions[].dependent_policies`, and a
refused run's verdict in `dependent_policies`. The manual path depends on the
change, and the refusal's help names the one that applies. Before a drop, change the
policies so they no longer read the column, then re-plan the drop. A type change
PostgreSQL runs in place, such as that widening, can run in one transaction that
drops the policies, runs the change, and recreates them: outside one, the table is
briefly without them, which hides the rows a permissive policy admitted and shows the
rows a restrictive policy filtered out. A type change that rewrites the table cannot
take that path, because the transaction would block the table for the whole rewrite,
and copy-and-swap rebuilds the table's policies before it retypes the column, so it
meets the same refusal. Add a column of the new type instead, have the application write to both and backfill it, point the
policies at it and switch reads to it, then drop the old column once nothing uses it. A rename is not refused, because a policy follows
the column. `DROP COLUMN … CASCADE`, which drops the policies with the column, is
refused as `cascading-drop` instead. When a view and a policy both read the column,
the decision is `dependent-view`, and the help gives the same path for both. The planner
reads the policies from live facts, so the linter, which has none, never reports it,
and the server's own refusal remains the backstop for a policy created after
planning.

### `dependent-trigger`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation changes the type of, or drops, a column that a trigger's `UPDATE OF`
list or `WHEN` condition names. PostgreSQL refuses both while the trigger exists
(`cannot alter type of a column used in a trigger definition`, and `cannot drop
column … because other objects depend on it` for a drop), even a type change it would
otherwise relabel without a rewrite, so the statement could only fail. A trigger whose
function body reads the column does not count: the server records no dependency on
it and lets the change run. The change reaches partitions and inheritance children
the same way as for `dependent-view`. The plan names each trigger as `"trigger" ON
"schema"."table"` in `decisions[].dependent_triggers`, and a refused run's verdict in
`dependent_triggers`. The manual path follows the same three cases as
`dependent-policy`: before a drop, change the triggers so they no longer name the
column; around a type change PostgreSQL runs in place, drop the triggers, run the
change, and recreate them in one transaction; for a type change that rewrites the
table, add a column of the new type, backfill it, and point the triggers at it, since
copy-and-swap refuses a table with triggers. A rename is not refused, because a
trigger follows the column. A partition's clone of a trigger on its partitioned
parent is not named on its own: PostgreSQL drops the clones with the parent's trigger
and refuses to drop one alone. When a view or a policy also depends on the column,
the decision's reason names those first, and `dependent_triggers` still names the
triggers.

### `dependent-rule`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation changes the type of, or drops, a column that a rewrite rule reads in its
`WHERE` condition or its actions. PostgreSQL refuses both while the rule
exists (`cannot alter type of a column used by a view or rule`, and `cannot drop column
… because other objects depend on it` for a drop), even a type change it would otherwise
relabel without a rewrite, so the statement could only fail. A rule counts wherever it
is defined: a rule on another table, or a rule a view carries beside its query, blocks
the change too. A view's own query is a rule as well, and is named under
`dependent-view` instead.
The change reaches partitions and inheritance children the same way as for
`dependent-view`. The plan names each rule as `"rule" ON "schema"."table"` in
`decisions[].dependent_rules`, and a refused run's verdict in `dependent_rules`, which
is the form `DROP RULE` takes. The manual path follows the same three cases as
`dependent-policy`. When a view, a policy, or a trigger also depends on the column, the
decision's reason names those first, and `dependent_rules` still names the rules.

### `dependent-publication`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation changes the type of, or drops, a column that a publication's column list
or row filter for the table names. PostgreSQL refuses both while the publication names
it (`cannot alter type of a column used by a publication WHERE clause`, which it says
for a column list too, and `cannot drop column … because other objects depend on it`
for a drop), so the statement could only fail. A publication that publishes the table
without a column list or row filter does not count. The change reaches partitions and
inheritance children the same way as for `dependent-view`. The plan names each
publication as `"publication"` in `decisions[].dependent_publications`, and a refused
run's verdict in `dependent_publications`. The manual path: before a drop, remove the
column from the publications' column lists and row filters with `ALTER PUBLICATION ...
SET TABLE`; around a type change, remove it, run the change, and add it back, knowing
that until it is back subscribers do not receive the column, or receive rows the row
filter would have held back. A rename is not refused, because a publication follows the
column. When a view, a policy, or a trigger also depends on the column, the decision's
reason names those first, and `dependent_publications` still names the publications.

### `dependent-generated-column`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation changes the type of, or drops, a column that a generated column's
expression reads. PostgreSQL refuses both while the generated column exists (`cannot
alter type of a column used by a generated column`, and `cannot drop column … because
other objects depend on it` for a drop), even a type change it would otherwise relabel,
so the statement could only fail. PostgreSQL 14 is the exception for a drop: it drops
the generated column along with the column without saying so, so there the refusal is
what keeps the generated column. The plan names each generated column as
`"schema"."table"."column"` in `decisions[].dependent_generated_columns`, and a refused
run's verdict in `dependent_generated_columns`. Drop those generated columns first,
then re-plan. Adding a `STORED` generated column back afterwards, or changing its
expression instead, rewrites the table. A partition's copy of the table's own
generated column is not named on its own, since dropping the table's copy drops it
and PostgreSQL refuses to drop it alone. A generated column that an earlier statement
of the same plan drops does not count. Within one `ALTER TABLE`, PostgreSQL runs every
drop before its other operations, wherever the drop is written, and runs the drops
themselves in the order written. So a type change ignores a generated column the
statement drops anywhere, while a drop ignores only one dropped before it: `DROP
COLUMN total, DROP COLUMN amount` runs, and `DROP COLUMN amount, DROP COLUMN total` is
refused. A `diff` plan drops generated columns before the columns they read. A copy
the drop leaves in place still counts, such as a child's copy under `ONLY` or one the
child declares itself. When a view, a policy, or a trigger also depends on the column,
the decision's reason names those first, and `dependent_generated_columns` still names
the generated columns.

### `partition-key`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation changes the type of, or drops, a column in the partition key of the
table or of a partitioned table below it that the change reaches. PostgreSQL never
does either (`cannot alter column "…" because it is part of the partition key of
relation "…"`, SQLSTATE `42P16`), whether the key names the column directly or uses
it in an expression, so the statement could only fail. The plan names each
partitioned table in `decisions[].partition_key_tables`, and a refused run's verdict
in `partition_key_tables`. There is no in-place path: create a new partitioned table
with the new column definition and move the rows into it. A sub-partition's key
counts against a recursive change and not against one under `ONLY`. The partition key
is judged before every other dependent, since no object can be moved aside to let the
change run.

### `not-null-without-default`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |


The operation adds a `NOT NULL` column that nothing fills (no default, identity, or
generation expression of its own, and no `DEFAULT` on its domain) to a table that
holds rows. The column is `NOT NULL` whether the statement spells it or it comes from
the column's domain or an inline `PRIMARY KEY`. The rows counted are the table's and
those of its partitions and inheritance children that store rows locally; a foreign
table's rows are not read, since PostgreSQL does not check them. Every existing row would hold `NULL` in the new column, so PostgreSQL
refuses the statement (`column "…" of relation "…" contains null values`, SQLSTATE
`23502`), and only after it has queued for and taken the table's `ACCESS EXCLUSIVE`
lock and checked the rows. The statement could only fail. Give the column a constant
default instead, which PostgreSQL stores in the catalog without rewriting the table
(`fast-default`), or add the column without `NOT NULL`, backfill it, and set `NOT
NULL` afterwards, which the planner runs as its safer sequence (`safer-idiom`). When
the `NOT NULL` comes from the column's domain, neither path exists: a domain with a
constraint rewrites the table whatever the default, and the column cannot shed the
domain's `NOT NULL`. The decision's `not_null_from_type` names the domain, and the
help says to add the column with the type the domain chain ends in, carrying the
chain's constraints on the column instead. The same column given a default is a
`type-rewrite`, not a refusal for `NULL`s, and its decision's `constrained_type`
names the domain for the same path. A `migrate` refusal's verdict carries both
fields too. An
empty table has no rows to fill, so the same statement is `metadata-only` there, and
a column the table already has is not refused, since `ADD COLUMN IF NOT EXISTS`
skips it, unless the same statement drops the column first. The planner asks the
server: it adds the column to a one-row temporary table, where PostgreSQL's own
refusal says whether the column is `NOT NULL` and nothing fills it, and only then reads whether the table holds
rows, reading at most one row and never waiting for a lock. A read that another
session's lock blocks fails the plan rather than guessing. The linter has no live facts and never
reports it. Rows a row-level security policy hides from the role do not count, and
the server's own refusal remains the backstop for them and for rows inserted after
planning.

### `column-limit`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |


The operation adds a column to a table that has used all 1,600 of PostgreSQL's column
numbers. Every column a table has ever had holds a number, and a dropped column keeps its
number until the table is rebuilt, so a table that has added and dropped columns over the
years reaches the limit with far fewer live columns. PostgreSQL refuses the add (`tables
can have at most 1600 columns`, SQLSTATE `54011`) after taking the table's `ACCESS
EXCLUSIVE` lock. An add reaches every partition and inheritance child, each numbering its
columns on its own, so the fullest of them decides. In a statement that adds several
columns, each takes the next number left in statement order, and only the adds past the
last one are refused. Copy the table at the limit into a new one, which gives the columns
new numbers from one; `VACUUM FULL` rewrites the rows but keeps the numbers. When the
table at the limit is a partition, detach it and attach the copy in its place; when it is
an inheritance child, make the copy inherit from the same parent. The plan names the
tables at the limit and the numbers the table has free in `decisions[].column_limit`,
and the help offers adding fewer columns only when some are free. The planner reads the
highest number from the catalog; the linter has no live facts and never reports it.

### `tablespace-not-found`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

A `SET TABLESPACE` on a partitioned parent names a tablespace the server does not have.
PostgreSQL looks the tablespace up before it changes anything and refuses the statement
(`tablespace "…" does not exist`, SQLSTATE `42704`). The planner reads `pg_tablespace` by
the name the statement gives and refuses the statement with class `environmental`: create
the tablespace, or name one that exists, then re-plan. A `SET TABLESPACE` on a table with
storage is `relocation` whatever it names, since its route refuses before anything runs
anyway. The linter has no live facts and never reports it.

### `tablespace-create-denied`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

A `SET TABLESPACE` on a partitioned parent names a tablespace the connected role holds no
`CREATE` privilege on. PostgreSQL checks that privilege before it changes anything and
refuses the statement (`permission denied for tablespace …`, SQLSTATE `42501`), except for
the database's default tablespace, which every role may use without the grant. The
planner asks the server the same question, `has_tablespace_privilege(tablespace, 'CREATE')`,
which counts the roles the connected role inherits and passes a superuser, and skips it
for the database's default tablespace as PostgreSQL does. The refusal carries reason
`insufficient-privileges` and class `environmental`: grant `CREATE` on the tablespace to the
role, or name the database's default tablespace, then re-plan. The linter has no live facts
and never reports it.

### `cascading-drop`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The operation is a `DROP COLUMN`, `DROP CONSTRAINT`, or `DROP INDEX` with `CASCADE`.
PostgreSQL then also drops whatever depends on the target: a view, materialized
view, or row-level security policy that reads the column, or another table's foreign key on a dropped primary key
or unique constraint. Those objects are not named in the statement, so the plan
cannot show them, and dropping a foreign key locks the table that holds it, which the
one-table lock does not cover. `DROP INDEX CONCURRENTLY` does not accept `CASCADE`
either, so there is no online form to suggest. Drop each dependent object as its own
change, then resubmit without `CASCADE`: PostgreSQL then refuses the drop while
anything still depends on the target. The refusal is read from the statement alone,
so the linter reports it too.

### `unsupported-operation`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

pg-sprite does not recognize the operation and will not run it. Fail-closed:
an unclassified statement is never executed.

### `destructive`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| warning on a plan `--allow-destructive` acknowledged; without it `migrate` refuses the statement as `destructive-change` | per the routing decision | per the routing decision | 2 unless acknowledged |

The change discards live data or structure: `DROP COLUMN`, `DROP TABLE`,
truncating conversions, a dropped constraint or index, a detached partition
(its rows leave the table), or `DROP NOT NULL` (which discards the same guarantee as dropping the equivalent constraint;
`DROP DEFAULT` is deliberately not destructive — a default guarantees nothing
about existing rows and is recreated by a metadata-only statement). Emitted
alongside the routing decision as a warning so destructive intent is always
visible in review. `migrate --alter` runs such a statement only when
`--allow-destructive SCHEMA.TABLE` names the table; without it the apply and the
dry run end in a `destructive-change` refusal verdict instead of a plan, and
`migrate --desired` refuses a destructive plan whole unless `--expect-fingerprint` pins the
reviewed plan and `--allow-destructive` names the table.

### `concurrent-in-transaction`

| Verdict | Lock | Scan / rewrite | Lint exit |
|---|---|---|---|
| lint error — the script fails at this statement | none: PostgreSQL refuses the statement before it starts | — | 2 |

A `CONCURRENTLY` operation (`CREATE INDEX`, `DROP INDEX`, `REINDEX`, or `DETACH
PARTITION`) sits inside a transaction block the script opens with `BEGIN` or
`START TRANSACTION`. PostgreSQL refuses every `CONCURRENTLY` form inside a block,
so the script stops at that statement and the whole block rolls back. Move the
statement out of the block and run it on its own. Only `lint` reports this code:
it is a property of the script, and `migrate` takes one statement at a time.

### `validate-in-transaction`

| Verdict | Lock | Scan / rewrite | Lint exit |
|---|---|---|---|
| lint warning — runs, but blocks | the lock the earlier statement took, held until `COMMIT` | full validation scan under that lock | 0 on its own; 2 for a script, whose `BEGIN` and `COMMIT` are error findings |

A `VALIDATE CONSTRAINT` sits inside a transaction block the script opens with
`BEGIN` or `START TRANSACTION`, after an earlier statement in the same block locked
the same table. The usual case is the `ADD CONSTRAINT ... NOT VALID` it validates.
A lock is held until the block ends, so the validation scans every row while the
table is still under the earlier statement's lock: `ACCESS EXCLUSIVE` for a `CHECK`,
which blocks reads and writes, and `SHARE ROW EXCLUSIVE` for a foreign key, which
blocks writes. On its own, `VALIDATE` takes only `SHARE UPDATE EXCLUSIVE`, which
blocks neither. Commit before the `VALIDATE` so it runs in a transaction of its own.

Lint follows the block the way PostgreSQL does. A `BEGIN` inside an open block keeps
its locks. `ROLLBACK TO SAVEPOINT` releases the locks taken since the savepoint, and
`RELEASE SAVEPOINT` keeps them. `REINDEX TABLE` holds `SHARE` on the table, `TRUNCATE`
holds `ACCESS EXCLUSIVE`, and `LOCK TABLE` holds the mode it names, which counts from
`SHARE` up. A table renamed in the block keeps its lock under the new name. An earlier
statement that takes `SHARE UPDATE EXCLUSIVE` alone, such as `SET STATISTICS`, does
not count. Lint matches tables by the name each statement gives, so it does not see a
lock a statement takes on a table it does not name: the table a foreign key
references, the table under an index that `DROP INDEX` names, a partition or child
that a statement reaches without naming it, or a table that `TRUNCATE ... CASCADE`
or a new trigger locks. Only `lint` reports this code: it is a property of the
script, and `migrate` takes one statement at a time.

### `rewrite-required`

| Verdict | Lock (as written) | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | would block | — | 2 |

The statement is not safe as written and pg-sprite could not construct an
online replacement: it blocks the table (for example `ADD COLUMN ... UNIQUE`,
where the column and the constraint arrive in one statement), or it is a
`RENAME COLUMN` / `RENAME TO` whose catalog flip breaks the running
application instances still using the old name
([`app-breaking-rename`](#app-breaking-rename)). Refused; rewrite the change
as separate online steps and dry-run each one. The rename alone can be run as
submitted under `--force SCHEMA.TABLE`.

### `backend-unavailable`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — nothing executes | — | — | 2 |

The plan routes to the copy-and-swap backend for an operation the engine does
not carry yet — a volatile column default, a stored generated column, a
relocation. Refused; nothing executes. A general type change (`type-rewrite`)
is the operation the backend carries today; until the others land they need a
manual online plan. One case is not a missing capability: when the only
operations routed there are `ADD COLUMN`s whose catalog-only proof met a lock
another session held, the refusal carries cause `add-column-probe-locked` and
class `environmental`, and planning the statement again once the lock is
released can run it natively.

### `unsupported-partitioned-parent`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The target is a partitioned parent and the statement would do what PostgreSQL
cannot do online there: adopt an existing index as a constraint (`ADD
CONSTRAINT ... USING INDEX`, not supported on a partitioned table in any
version), add a foreign key `NOT VALID` before PostgreSQL 18, or build an index
as a blocking statement. Refused; nothing executes.

A plain `CREATE INDEX` on a partitioned parent is not one of these: PostgreSQL
cannot run `CREATE INDEX CONCURRENTLY` there, so the plan carries the
statement itself with the `partitioned-index-build` execution, and the run
creates the parent's index with `ON ONLY`, builds each partition's index
concurrently, and attaches it. Running the same statement again resumes an
interrupted build ([design](partitioned-index-build-design.md)).

### `unsupported-statement`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The planner found no known safe path for the statement and no more specific
refusal cause applies (for example `CLUSTER ON`, `SET LOGGED`, or an
`EXCLUDE` constraint). Refused; run the change through a maintenance window
or rework it into forms the planner classifies. The dry run and the run
path report this refusal under the same code, and both name the refused
operation when the classifier recognized which part of the statement it
cannot route.

### `declarative-foreign-key`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The live table has a foreign key into another schema that the plan's
`ForeignKeySchemas` does not list. A desired file can qualify a reference only
with a listed schema, so it cannot declare that key, and `diff` plans its drop
whatever the file says. The drop is shown for review and refused, so a
desired-state run never removes a key the file had no way to keep. To remove
it, run the statement with
`pg-sprite migrate --alter --allow-destructive SCHEMA.TABLE`.

Every other foreign-key change runs. A key the desired file drops runs as a
destructive `DROP CONSTRAINT`; a key it adds runs as
`ADD CONSTRAINT ... NOT VALID` followed by `VALIDATE CONSTRAINT`; and a
changed key runs as the drop and the add.

### `foreign-key-refused`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The run was given `--refuse-foreign-keys` (`PGSPRITE_REFUSE_FOREIGN_KEYS`), a
rule a project turns on to keep foreign keys out of its schema, and the plan
adds one: an `ALTER TABLE ... ADD FOREIGN KEY`, or the `CREATE TABLE` of a new
table that declares one. The class is `project-rule`. A key the live table
already has, kept as it is, is not refused, and neither is its drop. Changing
a key, or moving it to a new name, plans an added key, so it is refused. A
statement pg-sprite refuses for its own reasons keeps that reason. A file with row security
is refused whole when it declares a foreign key, even one the live table
already has. Remove the key from the desired file, or drop the flag for this
run. The flag is off by default.

### `table-not-found`

| Verdict | Lock | Scan / rewrite | Dry-run exit |
|---|---|---|---|
| refused — never executed | — | — | 2 |

The target table does not exist on the session `search_path`, so the dry
run classified the statement from zero facts — the conservative worst
case — and running without `--dry-run` would fail. The plan report carries
`table_exists: false` so automation can see the same state the diagnostic
reports. Fix the table name (or create the table) and dry-run again.
