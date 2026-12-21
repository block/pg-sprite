# The suggest report contract

The suggest report is the machine-readable result of `pg-sprite suggest` — the offline
advisory surface that maps DDL that is risky as written to the safer native form the engine
would run instead. It runs the same parse-and-classify pipeline as the front doors, with
zero live facts and no database, and it never gates: `suggest` always exits zero on a valid
script; `pg-sprite lint` owns the gate. This document is the contract: the fields, the
closed vocabularies, and the behavior required of a consumer. The Go source of truth is
`pkg/suggest`; tests in `pkg/suggest` and `internal/cli` pin everything documented here.

## Versioning: `format_version`

Every report carries `format_version`. A consumer that does not recognize the version must
**reject the report** — never guess at field semantics. The version covers the field shape
and the closed vocabularies below (caveats, guidance codes, and the embedded planner
reasons and execution contracts): adding a value to any of them is a contract change and
bumps `format_version`, even if no field is added or renamed.

The current version is **7**: version 7 added `no-default-partition` to the Caveats
vocabulary; version 6 added `add-integer-primary-key` to the
Guidance vocabulary; version 5 added `alter-column-type-in-place`; version 4 added `coordinated-constraint-rename`; version 3 added `expand-contract-column` and
`coordinated-table-rename` to the Guidance vocabulary and admitted `app-breaking-rename`
as a suggestion `reason`; version 2 added `name-constraint-then-validate` and
`unique-index-then-constraint` to the Guidance vocabulary.

### Relationship to the plan and lint reports

The suggest report, the [lint report](lint-report.md), and the
[plan report](plan-report.md) are **versioned independently** — each carries its own
`format_version`, and they move separately. They share vocabularies: a suggestion's
`reason` draws from the plan report's Reasons set and its `execution` from the plan
report's Execution contracts, and the suggest `format_version` pins the generation of
those sets a suggest consumer must understand, exactly as the plan and lint versions do
for their consumers. All three reports impose the same rule on unknown values, stated in
the next section.

## Consumer behavior for unknown values

Every enum field draws from a closed vocabulary listed here. A consumer that meets a value
it does not recognize must **fail closed** — treat the suggestion as unknown, refuse to run
its sequence, and surface it rather than ignore it. A caveat you cannot interpret may be the
one that says the sequence must not run inside your transaction.

## Report fields

| Field | Type | Presence | Meaning |
|---|---|---|---|
| `format_version` | int | always | Contract version; reject unknown versions. |
| `suggestions` | array | always | The advisory results in statement order, one per safer-idiom decision; `[]` (never `null`) means every statement is already in its safest known form or is outside the advisory surface (refusals, table rewrites, and destructive drops are lint findings). |

## Suggestion fields

Every suggestion carries **exactly one** of `recommended` and `guidance`: a constructed
rewrite, or the typed manual path when the planner cannot construct one. Silence is not an
outcome — every statement `lint` flags `blocking-idiom` or `app-breaking-rename` appears
here.

| Field | Type | Presence | Meaning |
|---|---|---|---|
| `statement` | int | always | 1-based index of the statement in the script. |
| `line` | int | always | 1-based source line of the statement's first token, so a consumer can annotate the advice onto the file it came from. |
| `column` | int | always | 1-based source column of the statement's first token. |
| `original` | string | always | The statement's **verbatim source text** (without the trailing semicolon), so it can be found in the source by exact match. |
| `operation` | string | always | Operator-facing label of the risky operation. Display only — never branch on it. |
| `reason` | string | always | The classifier's typed cause, drawn from the plan report's Reasons vocabulary: `safer-idiom` for a statement with a safer native form, `app-breaking-rename` for a column or table rename the engine refuses to run as written. |
| `recommended` | array | when constructible | The ordered safer SQL to run instead. A safer form of the submitted statement, not a semantic equivalent — it converges on the same declared end state with different locking, transactionality, and failure modes, which `caveats` names. |
| `execution` | string | with `recommended` | The typed execution contract for `recommended`, drawn from the plan report's Execution contracts vocabulary (`autocommit-each-step`: each step in its own implicit transaction, never inside an enclosing transaction block; a failed step leaves partial state the runner must detect and recover). Present exactly when `recommended` is. |
| `caveats` | array | with `recommended` | The typed conditions under which the recommendation differs from the original (see Caveats). Never empty when present — a rewrite with no trade would be the same statement. |
| `guidance` | string | when not constructible | The typed manual path (see Guidance). The submitted form still blocks the table, or still breaks the running application; this names what to do about it. |

## Caveats (`caveats`)

The caveats are **independent — no caveat implies another**; a sequence carries every
caveat that applies to it. (`non-transactional` does not imply `separate-transactions`:
the first says a step refuses a transaction block, the second says the steps must not
share one.)

| Value | Meaning |
|---|---|
| `non-transactional` | The sequence contains a CONCURRENTLY statement, which cannot run inside a transaction block. |
| `separate-transactions` | The steps must commit separately — the weaker locks the sequence exists for are held to commit, so one enclosing transaction reproduces the blocking the rewrite avoids. |
| `invalid-index-on-failure` | A failed or cancelled concurrent build leaves an INVALID index that must be detected (`pg_index.indisvalid`) and dropped or rebuilt before retrying. |
| `detach-finalize-on-failure` | An interrupted concurrent detach leaves the partition half-detached; it must be finished with `DETACH PARTITION FINALIZE`. |
| `no-default-partition` | The concurrent detach runs only when the parent has no `DEFAULT` partition. PostgreSQL refuses it outright otherwise (`cannot detach partitions concurrently when a default partition exists`, in every supported version), so the blocking `DETACH PARTITION` is the only detach for that parent, or the `DEFAULT` partition has to be detached first. The advice is offline and cannot see whether the parent has one; `migrate` reads the catalog and refuses the concurrent detach there before anything runs. |
| `validation-scan` | The VALIDATE step still scans every row — the rewrite trades the lock strength, not the scan. |
| `scaffold-constraint-on-failure` | A failed VALIDATE leaves the NOT VALID constraint the sequence added on the live table, and replaying the sequence then fails at the ADD CONSTRAINT step (`duplicate_object`). The runner must detect the leftover constraint (`pg_constraint`) and resume from the VALIDATE step, or drop it and restart. |

## Guidance (`guidance`)

Each guidance code has its own heading so it has a stable anchor — the CLI's `docs:`
lines link a refusal's guidance straight to its entry here, the same way each diagnostic
code anchors into the
[online-DDL reference](postgres-online-ddl-reference.md#dry-run-diagnostic-codes). The
steps a guidance names are yours to run: unlike a constructed rewrite, pg-sprite will not
construct or execute them.

### `split-statement`

**Emitted for:** any risky operation inside a multi-operation statement.

Rewrites are constructed only for single-operation statements — a partial rewrite of a
compound ALTER would be misleading. Split the statement into one operation per statement
and advise again. The one compound statement with a rewrite, a live check constraint
dropped and added again under its own name (`DROP CONSTRAINT c, ADD CONSTRAINT c CHECK
(…)`), needs the live table to tell its drop is of a check constraint, so offline `suggest`
still names this guidance for it; `migrate --alter` reads the table and runs its
[safer sequence](safer-sequences.md#the-substitutions-the-planner-makes-today).

### `add-column-then-constraint`

**Emitted for:** `ADD COLUMN` with an inline UNIQUE / PRIMARY KEY / FOREIGN KEY, or with an
inline CHECK the planner does not split (one marked `NO INHERIT`, or `ADD COLUMN IF NOT EXISTS`).
A single-operation `ADD COLUMN` whose inline constraints are plain CHECKs gets the constructed
rewrite instead: the column alone, each check `NOT VALID`, then each `VALIDATE CONSTRAINT`, with
the caveats of the `NOT VALID` pattern.

The inline constraint builds or validates under the ADD COLUMN's ACCESS EXCLUSIVE lock.
Add the plain column first, then build the constraint as a separate `ADD CONSTRAINT`
with its online pattern.

### `pre-add-validated-check`

**Emitted for:** `ATTACH PARTITION`.

The attach scans the child under `ACCESS EXCLUSIVE` unless a validated CHECK matching the
partition bound already exists on the child, scans the parent's `DEFAULT` partition unless a
validated CHECK there excludes the bound, and builds each parent index the child lacks. Pre-add
both CHECKs (NOT VALID, then VALIDATE), build the parent's indexes on the child with
`CONCURRENTLY` (a unique one backing its constraint through `ADD CONSTRAINT … USING INDEX`),
attach, then drop the CHECKs. The CHECKs cannot be constructed from the statement alone, so
`suggest` offers no rewrite; `migrate --alter` builds them from the live catalog and runs the
whole pattern itself, unless the parent has a `DEFAULT` partition or a bound, index, or key
it cannot prove or give ([refusals](capabilities.md#partitioned-tables)). The steps are in the
[online-DDL reference](postgres-online-ddl-reference.md#safe-pattern-attach-a-partition-without-a-scan-or-an-index-build).

### `not-null-scaffold`

**Emitted for:** `ADD CONSTRAINT … NOT NULL`.

Prove the invariant with a NOT VALID CHECK (`col IS NOT NULL`) plus an online VALIDATE,
then the NOT NULL constraint is a catalog flip — the same scaffold sequence the
`SET NOT NULL` form gets constructed.

### `name-constraint-then-validate`

**Emitted for:** `ADD CHECK` / `ADD FOREIGN KEY` whose `NOT VALID` rewrite could not be
constructed from the statement.

Name the constraint, add it `NOT VALID`, then `VALIDATE` it online: the same sequence the
constructed rewrite emits. A statement that names no constraint gets that rewrite too, under
the name PostgreSQL would choose first (`<table>_<column>_check`, `<table>_check`,
`<table>_<columns>_fkey`), because the `VALIDATE` step has to name it. A name an earlier
statement of the same script adds is numbered past (`<table>_<column>_check1`), as the
server would number it. Suggest reads no live table, so it cannot see a name the schema
already uses, nor tell a bare reference to the table's own name, which
reads as its whole row unless the table has a column by that name. A dry-run against the
target reads both and names the constraint as the server would.

### `unique-index-then-constraint`

**Emitted for:** `ADD PRIMARY KEY` / `ADD UNIQUE` whose `USING INDEX` rewrite could not
be constructed from the statement: one with a `WITH (...)` storage parameter the sequence
cannot render faithfully, whose value is not a plain word, number, or string, contains a
backslash, or whose name is namespaced.

Build the unique index with `CREATE UNIQUE INDEX CONCURRENTLY` on the same columns, with the
key's `INCLUDE`, `NULLS NOT DISTINCT`, `WITH (...)`, and tablespace, then attach it with
`ALTER TABLE … ADD CONSTRAINT … USING INDEX`, keeping any `DEFERRABLE` and `INITIALLY
DEFERRED` — the same sequence the constructed rewrite emits.

### `expand-contract-column`

**Emitted for:** `ALTER TABLE … RENAME COLUMN`.

PostgreSQL runs the rename as a metadata-only catalog flip, but a rename cannot land
atomically across running application instances — code still referencing the old name
breaks the instant it commits, so `migrate` refuses it unless `--force` names the table.
There is no safer SQL to substitute: the safe path is a sequence the application follows.
Add the new column, dual-write and backfill it, switch reads to it, then drop the old
column as its own reviewed change.

### `coordinated-table-rename`

**Emitted for:** `ALTER TABLE … RENAME TO`.

The same catalog flip with the same application-side break, at table scope. No safer SQL
exists; coordinate the rename with the application deploy that adopts the new name — a
compatibility view under the old name, or a deploy that switches names in the same window
— and run the rename with `--force` naming the table once that coordination is in place.

### `coordinated-constraint-rename`

**Emitted for:** `ALTER INDEX … RENAME TO` on an index that backs a primary-key, unique,
or exclusion constraint, by a live plan (`migrate`, `migrate --dry-run`).

Renaming such an index renames its constraint too, and `INSERT … ON CONFLICT ON
CONSTRAINT <name>` and error handling that match the constraint's name break the instant
it commits. Coordinate the rename with the application deploy that stops naming the old
constraint. Offline `suggest` and `lint` cannot tell such an index from a plain one, so
they never emit this code.

### `alter-column-type-in-place`

**Emitted for:** never by a suggestion. A `pg-sprite migrate` refusal verdict with reason
`destructive-change` carries it when one `ALTER TABLE` drops a column and adds a column
of the same name back (`DROP COLUMN qty, ADD COLUMN qty bigint`).

The drop discards every value the column holds and the re-added column starts empty,
which is rarely what a change of type means. To keep the values, change the column in
place: `ALTER TABLE ... ALTER COLUMN qty TYPE bigint USING qty::bigint` converts each
value instead. If discarding the values is the intent, rerun the statement with
`--allow-destructive` naming the table.

### `add-integer-primary-key`

**Emitted for:** never by a suggestion. A `pg-sprite migrate` refusal verdict with reason
`copy-and-swap-refused` and cause `copy-and-swap-pk-unsupported` carries it when the table
has no primary key at all.

Copy-and-swap copies the table in ranges of one `smallint`, `integer`, or `bigint`
primary-key column and keys the changes it replays on it. Add that key online, over a
column that already identifies each row or over a new `bigint` column filled from a
sequence, then run the change again, which checks the table's other shape facts, such as its
replica identity and foreign keys: [primary-keys.md](primary-keys.md#add-a-primary-key-online)
walks both. A table whose key is `uuid`, text, composite, or `DEFERRABLE` is refused under
the same cause with no guidance: a table has one primary key, and pg-sprite has no online
route that replaces it
([primary-keys.md](primary-keys.md#tables-with-a-uuid-text-composite-or-deferrable-key)).

## The rewrite table: operation → safer form → caveats

This is the specification of the advice — which safer native idiom each risky-as-written
operation gets, and what changes about how you must run it. It is useful even without
running pg-sprite: it is the "which safer idioms leave what behind when they fail" table
for PostgreSQL online DDL (background in
[postgres-online-ddl-reference.md](postgres-online-ddl-reference.md)).

| Operation as written | Recommended safer form | Caveats |
|---|---|---|
| `CREATE INDEX` / `DROP INDEX` / `REINDEX` (non-concurrent) | The `CONCURRENTLY` form of the same statement | `non-transactional`, `invalid-index-on-failure` |
| `ALTER TABLE … DETACH PARTITION` (non-concurrent) | `DETACH PARTITION … CONCURRENTLY` | `non-transactional`, `detach-finalize-on-failure`, `no-default-partition` |
| `ALTER TABLE … ALTER COLUMN … SET NOT NULL` | `ADD CONSTRAINT … CHECK (col IS NOT NULL) NOT VALID` → `VALIDATE CONSTRAINT` → `SET NOT NULL` → `DROP CONSTRAINT` (scaffold) | `separate-transactions`, `validation-scan`, `scaffold-constraint-on-failure` |
| `ALTER TABLE … ADD PRIMARY KEY` / `ADD UNIQUE` | `CREATE UNIQUE INDEX CONCURRENTLY` → `ADD CONSTRAINT … USING INDEX` | `non-transactional`, `separate-transactions`, `invalid-index-on-failure` |
| `ALTER TABLE … ADD CHECK` / `ADD FOREIGN KEY` | `ADD CONSTRAINT … NOT VALID` → `VALIDATE CONSTRAINT` | `separate-transactions`, `validation-scan`, `scaffold-constraint-on-failure` |
| `ALTER TABLE … ADD COLUMN … CHECK (…)` (inline `CHECK`s only) | `ADD COLUMN` without the checks → `ADD CONSTRAINT … CHECK (…) NOT VALID` per check → `VALIDATE CONSTRAINT` per check | `separate-transactions`, `validation-scan`, `scaffold-constraint-on-failure` |

An operation with a constructed rewrite that this table does not cover is a contract
violation: `pkg/suggest` fails closed rather than emitting caveat-less advice, and a test
walks every safer-idiom path the planner produces so the gap is caught in CI, not in a
consumer's report.

## Examples

A constructed rewrite (`pg-sprite suggest --json` over
`CREATE INDEX t_c_idx ON t (c)`):

```json
{
  "format_version": 7,
  "suggestions": [
    {
      "statement": 1,
      "line": 1,
      "column": 1,
      "original": "CREATE INDEX t_c_idx ON t (c)",
      "operation": "CREATE INDEX t_c_idx",
      "reason": "safer-idiom",
      "recommended": ["CREATE INDEX CONCURRENTLY t_c_idx ON t USING btree (c)"],
      "execution": "autocommit-each-step",
      "caveats": ["non-transactional", "invalid-index-on-failure"]
    }
  ]
}
```

A guidance suggestion (`ALTER TABLE t ALTER COLUMN c SET NOT NULL, ADD COLUMN d int`):

```json
{
  "format_version": 7,
  "suggestions": [
    {
      "statement": 1,
      "line": 1,
      "column": 1,
      "original": "ALTER TABLE t ALTER COLUMN c SET NOT NULL, ADD COLUMN d int",
      "operation": "ALTER COLUMN c SET NOT NULL",
      "reason": "safer-idiom",
      "guidance": "split-statement"
    }
  ]
}
```

## Text output

Without `--json`, suggestions render in the same compiler-diagnostic grammar as the
dry-run and diff reports: each risky statement leads its group under the conventional
`name:line:column:` label (where `name` is the advised file path or `<stdin>`), the
classification is a `warning[reason]:` entry beneath it, the safer sequence (or the
guidance code naming the manual path) follows as a `help:` entry with its caveats, a
`docs:` entry links the reference anchors, and the report closes with a `suggest:`
summary. The text form is for humans; automation consumes the JSON report. A clean
script prints nothing and always exits zero.
