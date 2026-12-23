# Refusal classes: a routing contract above reasons

**Decision: every refusal carries a machine-readable `class` that tells a consumer what
kind of boundary it reached.** `reason` continues to identify the immediate cause; `class`
answers the next question: wait for engine capability, hand the work to its owner, use the
named safer idiom, or change the run environment.

Every refused statement has an `outcome`, a typed `reason`, a typed `class`, explanatory `detail`, and,
where one exists, a `safer_idiom`. Exit code 2 means nothing committed. That is enough to explain a
single refusal, but not enough to route it: `unsupported-statement` alone covers a data
backfill, an imperative `CREATE TABLE`, a permanently unsafe `CREATE INDEX IF NOT EXISTS`,
and an admitted `ALTER TABLE` operation for which the planner has no route. Those are not
the same kind of answer.

## The decided vocabulary

The refusal verdict carries `class`, with exactly six values:

| Class | Meaning | Consumer action |
| --- | --- | --- |
| `capability-boundary` | The engine cannot do this yet, or has no implemented safe route. This is a T2 capability. | Wait for the capability or escalate. |
| `no-online-safety-problem` | There is nothing for an online schema-change engine to make safe; another tool class owns the work, or the operator runs it directly. | Hand the statement to the named owner. |
| `by-design` | pg-sprite permanently refuses this form — because PostgreSQL offers no online mechanism in any supported version, or because a safer idiom exists; the verdict names the idiom or the deliberate path. This is [RF-5](invariants.md#refusals-and-preflight-rf) seen from the consumer's side. | Use the safer idiom. For a single-relation plain `DROP INDEX` (not `CASCADE`), `REINDEX INDEX`, or `REINDEX TABLE`, `migrate --accept-blocking SCHEMA.TABLE` runs the blocking form under bounded budgets and exits 3 ([lock-budgeted-passthrough.md](lock-budgeted-passthrough.md)); otherwise run it outside pg-sprite in a maintenance window. |
| `environmental` | The change is supportable, but not here, now, or as this role: a size policy, exhausted budget, privilege, server version, stale plan, or catalog collision stopped it. | Retry, provision, upgrade, re-plan, or escalate. |
| `invariant-violation` | pg-sprite refused because its own input or state is incoherent — a report this build cannot have produced. This is a bug in pg-sprite, not a boundary of it; it is the refusal-verdict face of the fail-closed `ErrInvariantViolation` rule in [SAFETY.md](../SAFETY.md#rules-inside-the-core). | Report it with the verdict; do not retry, wait, or route elsewhere. |
| `project-rule` | A rule the caller turned on for its project refused the work, such as `--refuse-foreign-keys`. pg-sprite would run the change otherwise. | Change the schema to follow the rule, or turn the rule off for this run. |

`environmental` and `invariant-violation` have no capabilities-matrix tier. They describe the
run, not the operation. A supported operation can produce either without changing tier.

```text
┌──────────────────────────┬──────────────────────────────┐
│ class                    │ consumer route               │
├──────────────────────────┼──────────────────────────────┤
│ capability-boundary      │ wait / escalate              │
│ no-online-safety-problem │ hand to owner tool           │
│ by-design                │ use safer idiom              │
│ environmental            │ retry / provision / escalate │
│ invariant-violation      │ report a pg-sprite bug       │
└──────────────────────────┴──────────────────────────────┘
```

## The current reason-to-class map

The closed reason set is `verdict.Reasons()`. The tables below classify every current
emission, including desired-state admission. A reason with several rows is deliberately not a
class.

**The class is a property of the typed cause where one exists, and of the refusal site only
where none does.** Three reasons carry a second, typed discriminator beneath them —
`unsupported-partitioned-parent` carries a `preflight.PartitionRefusalCause`,
`copy-and-swap-refused` carries a `preflight.CopySwapRefusalCause` or a
`schemachange.RefusalCause`, and `unsupported-statement` carries an `executor.CreateShapeCause`
on the create path or, on the imperative path, the statement's `statement.Kind` or one of a
closed set of admission sentinel errors — and in each case the values of that discriminator
span more than one class. A single site can therefore emit several
classes (`admissionRefusalVerdict` in `pkg/migrate/verdicts.go` mints refusals for the
admission and partitioned key sentinels across three classes), so keying on the site would leave the class ambiguous and let a
completeness test pass with the wrong answer. Where a reason has no such discriminator, the
site is the key. The same rule applies when a broad reason gains a new cause or site: the
author classifies it explicitly; nothing is ever derived from the reason string.

The imperative front door's gate keys every statement it does not admit on the kind the parse
boundary in `pkg/statement` assigns (`gateRefusal` in `pkg/migrate/refusal_registry.go`), so a
`GRANT` (`statement.KindProvisioning`) is routed to provisioning and never to the data change
runner (`statement.KindDataChange`). A statement the parse boundary does not name is
`statement.KindOther`, the one catch-all left.

A table or enum type file reports every statement it refuses at once
(`*statement.RefusedStatementsError`, one `statement.Refusal` per statement, with its line and
column), so the author fixes them in one edit. When it refuses more than one, the verdict lists
them all in `refused_statements`, and the CLI prints each with where it starts. A row-security
file reports the same way for its table and index statements; its row-security statements still
stop at the first refused one.

The file still takes one verdict. An input error, such as a schema-qualified name, outranks every
refusal: the file takes no verdict, and the input error is what prints. Otherwise a partition
anywhere in the file decides the class, then the one-table and one-type rules, then the first
refused statement's kind.

A file the parser cannot read is not a refusal: it is `statement.ErrParseDesired`, carrying a
`*statement.SyntaxError` with the line, column and line text where the parser stopped.

### Reasons keyed on the site

| Existing `reason` | Refusal site or shape | `class` | `owner`, when present |
| --- | --- | --- | --- |
| `unsupported-statement` | DML such as an `UPDATE` backfill | `no-online-safety-problem` | `data-change-runner` |
| `unsupported-statement` | Grants, roles, row-level-security policies, publications, subscriptions | `no-online-safety-problem` | `provisioning` |
| `unsupported-statement` | `DROP TABLE`, views, functions, triggers, `CREATE EXTENSION` with `IF NOT EXISTS` or `CASCADE`, standalone sequences, and other catalog work the matrix marks ⚪ | `no-online-safety-problem` | `direct-operator` |
| `unsupported-statement` | Imperative `CREATE TABLE`; the detail already points to `diff` | `no-online-safety-problem` | `declarative-front-door` |
| `unsupported-statement` | A statement kind the parse boundary does not name (`statement.KindOther`): the engine may learn to route it, and no other owner is named to run it | `capability-boundary` | — |
| `unsupported-statement` | An admitted `ALTER TABLE` operation for which the planner has no route (`routeRefusalVerdict`); `plan.RouteRefusal` keys a planner refusal on the planner reason of the first refused operation, and every reason but the two tablespace reasons below takes this row | `capability-boundary` | — |
| `unsupported-statement` | Planner reason `tablespace-not-found` (`plan.RouteRefusal`): a `SET TABLESPACE` on a partitioned parent names a tablespace the server does not have, which PostgreSQL refuses with SQLSTATE `42704` before it changes anything. The same statement runs once the tablespace exists, so the server has to change, not the engine; a dry run and the run refuse alike, before anything executes. A statement with another refused operation beside it is `capability-boundary` instead, since the server change would not clear that one (`plan.RoutedRefusal`) | `environmental` | — |
| `insufficient-privileges` | Planner reason `tablespace-create-denied` (`plan.RouteRefusal`): a `SET TABLESPACE` on a partitioned parent names a tablespace, other than the database's default, that the connected role holds no `CREATE` on, which PostgreSQL refuses with SQLSTATE `42501` before it changes anything. The same statement runs once the role holds the grant; a dry run and the run refuse alike, before anything executes. A statement with another refused operation beside it is `capability-boundary` instead, since the server change would not clear that one (`plan.RoutedRefusal`) | `environmental` | — |
| `unsupported-statement` | Imperative admission sentinel `ErrUnsupportedSequenceStep` or `ErrUnnamedIndex`; create admission sentinel `ErrUnsupportedCreateStep` | `capability-boundary` | — |
| `unsupported-statement` | Imperative admission sentinel `ErrUniqueIndexPartitionKey`: a unique index on a partitioned table whose plain key columns lack the partition key of a partitioned table in the tree, or name a partition key column only under another collation or equality operator than the key's, or a tree partitioned by an expression. PostgreSQL rejects the index in every supported version, so no engine release runs it and the statement has to change | `by-design` | — |
| `unsupported-statement` | Imperative or create admission sentinel `ErrIfNotExistsUnsupported`; create admission sentinel `ErrDuplicateCreateName` (the sentinel forms of the `if-not-exists` and `duplicate-name` causes below) | `by-design` | — |
| `unsupported-statement` | Imperative admission sentinel `ErrNotAddKeyConstraint` or `ErrPartitionedKeyUnsupportedShape`: the partitioned key build takes a lone named `ADD PRIMARY KEY` or `ADD UNIQUE` over plain distinct columns, and refuses an unnamed constraint or one with `INCLUDE`, `NULLS NOT DISTINCT`, `DEFERRABLE`, `INITIALLY DEFERRED`, `WITH (...)`, `USING INDEX TABLESPACE`, `NOT VALID`, or `ONLY` before anything executes, in the dry run and the apply alike | `capability-boundary` | — |
| `unsupported-statement` | Partitioned key build sentinel `ErrPartitionedKeyParentConflict` (the parent already has a primary key, another constraint under the name, or a relation holding its index's name) or `ErrPartitionedKeyNullableColumn` (a primary key column allows `NULL`), returned before the build changed anything: before it began a partition's concurrent index build or gave any partition the key (`partitionedKeySentinels`, with the report's `changed` and `leaves`). The table has to change, not the engine; the same error after the build changed something is a failed verdict with the executor's code | `environmental` | — |
| `unsupported-statement` | Imperative admission sentinel `ErrNotAddForeignKey` or `ErrPartitionedForeignKeyUnsupportedShape`: the partitioned foreign key build takes a lone named `ADD FOREIGN KEY` over distinct columns referencing a schema-qualified table's listed columns or, with no list, its primary key, and refuses an unnamed foreign key, no list when the referenced table has no primary key, a deferrable one, or one of another number of columns, `NOT VALID`, `ONLY`, or an `ON DELETE` column list that names a column outside the foreign key or one twice, or, on PostgreSQL 14, which has no column list, any such list, before anything executes, in the dry run and the apply alike | `capability-boundary` | — |
| `unsupported-statement` | Partitioned foreign key build sentinel `ErrPartitionedForeignKeyParentConflict` (the parent already has another constraint under the name, or the same foreign key under another name), returned before the build gave any partition the foreign key (`partitionedForeignKeySentinels`). The table has to change, not the engine; the same error after a partition got its foreign key is a failed verdict with the executor's code | `environmental` | — |
| `unsupported-statement` | Partitioned foreign key build sentinel `ErrPartitionedForeignKeyReferencedTable`, returned before the build gave any partition the foreign key, or by the catalog admission a dry run and desired-state admission read before anything runs (`AdmitPartitionedForeignKeyCatalog`, `AdmitPlanPartitionedForeignKeys`), where a desired-state plan is refused whole: a partitioned, foreign, or view referenced table, a shape the build does not take yet. After a partition got its foreign key it is a failed verdict with the executor's code | `capability-boundary` | — |
| `unsupported-statement` | Create admission sentinel `ErrPartitionOfUnsupported` (the sentinel form of the `partition-of` cause below) | `capability-boundary` | — |
| `unsupported-statement` | A statement a desired file may not hold (`*statement.DisallowedStatementError`, `desiredFileRefusal`), keyed on its kind: a kind the imperative gate also refuses (data change, provisioning, catalog work such as a type, `statement.KindOther`) takes the gate's class and owner above; a change the gate admits or routes (`ALTER TABLE`, `DROP INDEX`, `REINDEX`, `ALTER INDEX ... RENAME`, `ALTER TYPE ... ADD VALUE`) is refused here because a desired file declares state. The detail names the object the statement declares (a comment, a trigger, a domain), so the author knows where it belongs instead | gate's class, or `by-design` | gate's owner, when present |
| `unsupported-statement` | A desired file's second `CREATE TABLE` (`*statement.SecondTableError`): one table per file | `by-design` | — |
| `unsupported-statement` | A statement in a desired enum type file other than its one `CREATE TYPE ... AS ENUM` that another desired file holds, such as a second type or row security (`*statement.EnumTypeFileError`, `statement.ErrEnumTypeAlone`), whose detail names the object and where it belongs: a second enum type in a file of its own, an index, a policy, or a row security change in its table's file; or a desired enum type that lists a label twice, lists the empty label, or lists one longer than 63 bytes (`statement.ErrEnumLabel`): one type per file, and every label one a plan can name and the server can add. A file that also holds a `CREATE TABLE` is a table file, so its `CREATE TYPE` takes the catalog-work class above, and its detail says the enum type belongs in a file of its own | `by-design` | — |
| `unsupported-statement` | A statement in a desired enum type file that no desired file holds, such as a comment, a view, or a label rename (`*statement.DisallowedStatementError`): refused as a table file refuses it, naming its object, so the author is not sent to another file that would refuse it again | gate's class, or `by-design` | gate's owner, when present |
| `unsupported-statement` | A statement in a desired extension file other than its one `CREATE EXTENSION` that another desired file holds, such as a second extension or a table (`*statement.ExtensionFileError`, `statement.ErrExtensionAlone`), whose detail names where it belongs; or a `CREATE EXTENSION` with `CASCADE` or an option given twice (`statement.ErrExtensionOption`). A statement no desired file holds is refused as a table file refuses it. A file that also holds a `CREATE TABLE` is a table file, so its `CREATE EXTENSION` takes the catalog-work class above | `by-design` | — |
| `unsupported-statement` | An extension the desired file declares that requires another extension the database lacks (`*schemadiff.UnsupportedChangeError`, cause `extension-requires-missing`): pg-sprite installs only what a file declares and never runs `CASCADE`, so each required extension is declared in its own file and converged first | `by-design` | — |
| `unsupported-statement` | An extension the desired file declares that the server does not offer, or not at the declared version (cause `extension-unavailable`, read from `pg_available_extensions`): its files must be installed on the server before anything can install it | `environmental` | — |
| `unsupported-statement` | An installed extension in another schema or at another version than its desired file declares (cause `extension-changed`): `ALTER EXTENSION ... SET SCHEMA` and `UPDATE` run the extension's own scripts, which the planner does not construct | `capability-boundary` | — |
| `unsupported-statement` | A statement in a desired sequence file other than its one `CREATE SEQUENCE` that another desired file holds, such as a second sequence or a table (`*statement.SequenceFileError`, `statement.ErrSequenceAlone`), whose detail names where it belongs; or a `CREATE SEQUENCE` the sequence door does not take, with `OWNED BY`, `IF NOT EXISTS`, a temporary or unlogged sequence, or values PostgreSQL would refuse (`statement.ErrSequenceOption`). A statement no desired file holds is refused as a table file refuses it. A file that also holds a `CREATE TABLE` is a table file, so its `CREATE SEQUENCE` takes the catalog-work class above | `by-design` | — |
| `unsupported-statement` | A sequence the desired file declares whose live parameters differ from the file's, or that is unlogged (`*schemadiff.UnsupportedChangeError`, causes `sequence-changed` and `sequence-persistence`): the owner changes the sequence with `ALTER SEQUENCE` or corrects the file, then plans again. A plan never alters a live sequence | `no-online-safety-problem` | `direct-operator` |
| `unsupported-statement` | A sequence the desired file declares that a column owns, a serial or identity column's or one attached with `OWNED BY` (cause `sequence-owned`): the detail names the column, whose table's file declares the sequence | `by-design` | — |
| `unsupported-statement` | A live label the desired enum type file no longer lists, with a new label listed in its place (`*schemadiff.UnsupportedChangeError`, cause `enum-value-removed`): the owner renames the label with the `ALTER TYPE ... RENAME VALUE` the detail names, or lists both labels in the file, then plans again. A dropped label with nothing in its place is not refused; the plan carries an `enum-label-kept` advisory | `no-online-safety-problem` | `direct-operator` |
| `unsupported-statement` | A desired enum type that lists the live labels in another order (cause `enum-value-reordered`): PostgreSQL cannot move a label, so the file is corrected to the live order | `by-design` | — |
| `unsupported-statement` | A changed index, primary key, or unique constraint whose temporary index name (the name with `_new`) the desired or live table already uses (cause `replacement-index-name`): the replacement is built under that name while the old index or key still enforces. An object the file declares under that name is renamed. An index the file does not declare is an earlier attempt's build: an unfinished one, or one with another definition, is dropped with `DROP INDEX CONCURRENTLY` before planning again, or on a partitioned table, which has no concurrent drop for its index, with the plain `DROP INDEX` when a lock on the table and every partition is acceptable. A valid one with the desired definition is not refused; the plan resumes after its build | `by-design` | — |
| `unsupported-statement` | A desired file that removes or changes an index, primary key, or unique constraint a foreign key references (cause `referenced-index`): PostgreSQL does not drop what a foreign key depends on, so the foreign key is dropped or changed first, or the index or key is kept. A foreign key on the same table that the plan drops first does not refuse it | `by-design` | — |
| `unsupported-statement` | A desired file that gives a new constraint the name of a live index it renames to another name (cause `renamed-index-name`): the index keeps its rule only by being renamed, and the constraint cannot take the name until it is, so the rename lands in one change and the constraint in the next | `by-design` | — |
| `unsupported-statement` | A desired file that gives a new constraint the name of a live unique index while another unique index the plan builds takes over that index's key, with or without a predicate (cause `moved-unique-rule`): the swap would drop the live index before the other is built, leaving the key without a unique rule while it builds, so the new index lands in one change and the constraint in the next | `by-design` | — |
| `unsupported-statement` | A statement of a desired file the server rejects as written while the planner builds it on the scratch schema (`*schemadiff.DesiredStatementError`, `schemadiff.ErrDesiredStatementRejected`): it names a column, function, type, role, schema, or collation that does not exist, puts an expression where the server does not accept it, or the like (SQLSTATE classes `0A`, `22`, `3F`, `42` other than a missing privilege, and `54`). The error carries the server's message and the statement; the file is corrected and planned again. Every desired table file is built on the scratch schema, for an existing table and a new one alike (except a new table whose create shape is already refused), so nothing runs | `by-design` | — |
| `unsupported-statement` | A desired table that uses an application's own object in a schema the request lists as an extension schema (`*schemadiff.NonExtensionObjectError`, `schemadiff.ErrNonExtensionObject`): a column type, default, index, constraint, or policy resolves to an object there that no extension installs. The detail names the object and the schema; the object is moved out of that schema, or the schema is no longer listed. The plan refuses it, for an existing table and a new one | `by-design` | — |
| `unsupported-statement` | A desired table file that also declares partitions of a table (`statement.ErrDesiredPartitions`, with the second table), a desired `CREATE TABLE ... PARTITION OF` in a row security file, or a desired `INHERITS` (`schemadiff.ErrDesiredPartitionOf`, `ErrDesiredInherits`) | `capability-boundary` | — |
| `unsupported-statement` | A desired partitions file that declares a `DEFAULT` partition (`statement.ErrDesiredDefaultPartition`), a partition with a `PARTITION BY` of its own (`statement.ErrDesiredSubpartition`), or a partition with any clause beside its bound (`statement.ErrCreatePartitionShape`), each wrapped in `*statement.PartitionsFileError` naming the statement; or a plan that would create a partition beside the parent's live `DEFAULT` partition (`*schemadiff.UnsupportedChangeError`, cause `partition-parent-default`) | `capability-boundary` | — |
| `unsupported-statement` | A desired partitions file that holds a statement that is not a `CREATE TABLE ... PARTITION OF` (`statement.ErrPartitionsFileStatement`), the partitions of a second parent (`statement.ErrPartitionsParent`), or one partition twice (`statement.ErrPartitionListedTwice`); or a missing partition whose bound overlaps a live partition or another partition the plan creates (cause `partition-bound-overlap`), refused before anything runs: the plan never moves a live partition's bound | `by-design` | — |
| `unsupported-statement` | A desired partitions file whose parent does not exist in `--schema` (cause `partition-parent-missing`: apply the parent's own file first) or is not a partitioned table (cause `partition-parent-not-partitioned`) | `environmental` | — |
| `unsupported-statement` | A storage parameter, column compression or storage, identity sequence, or serial sequence type difference the diff does not converge (`*schemadiff.UnsupportedChangeError`, causes `storage-parameters`, `column-storage`, `identity-sequence`, and `serial-sequence-type`): the owner changes it directly (`ALTER TABLE ... SET`, `ALTER COLUMN ... SET`, `ALTER SEQUENCE ... AS`), then declares it in the file. A `serial-sequence-type` refusal carries the sequence, its live and desired types, and whether the desired column's type differs too, as `SerialSequence`, except for a column with more than one owned sequence, where it is nil | `no-online-safety-problem` | `direct-operator` |
| `not-native-safe-rewrite-required` | A persistence (unlogged) or column collation difference (causes `persistence` and `collation-change`): converging it rewrites the table or column, which the planner does not construct | `capability-boundary` | — |
| `unsupported-statement` | Any other change the diff does not derive (causes `row-security`, `partition-key`, `partition-attachment`, `serial-default`, `added-column-collation`, `identity`, `generated`, `generated-check-name`, an unnamed check whose next generated name the server would truncate, `enum-type-kind`, a type name that holds a type other than an enum, and `sequence-kind`, a sequence name that holds a relation other than a sequence; `unsupportedChangeRefusal`) | `capability-boundary` | — |
| `unsupported-statement` | A single-index `DROP INDEX`, plain or `CONCURRENTLY`, of an index attached under a parent index (`attachedIndexDropRefusal`): PostgreSQL drops it only together with its parent, so the detail names the root partitioned index to drop instead | `by-design` | — |
| `unsupported-statement` | A single-index `DROP INDEX`, plain or `CONCURRENTLY`, of a partitioned or attached index that comes down to an index a primary key, unique, or exclusion constraint owns (`constraintIndexDropRefusal`): PostgreSQL removes it only with the constraint, so the detail names the `ALTER TABLE ... DROP CONSTRAINT` to run instead | `by-design` | — |
| `unsupported-statement` | A reviewed table drop (`migrate --drop-table`, `RunDropTable`) of a table in the engine's own `pgsprite` schema, such as the checkpoint table that records every table's copy-and-swap run (`engineSchemaDropRefusal`): that state is pg-sprite's, and no flag lifts the refusal | `by-design` | — |
| `unsupported-statement` | Cause `default-write-window`: an online `ATTACH PARTITION ... FOR VALUES` on a table with a `DEFAULT` partition when `--accept-default-write-window` (`Options.AcceptDefaultWriteWindow`) does not name the table (`defaultWindowRefusalVerdict`; the dry run's source is `AdmitOnlineAttachCatalog`): the proof that excludes the bound from the `DEFAULT` partition refuses its writes inside the bound until the attach commits, which pg-sprite never accepts on the operator's behalf; a host offers accepting the window by routing on the cause, and the same statement runs once the acknowledgement names the table | `by-design` | — |
| `unsupported-statement` | `planRefusal` in `pkg/migrate/desired.go`: a statement whose disposition this build does not know, or a plan whose aggregate disposition no statement carries | `invariant-violation` | — |
| `index-statement` | Plain `DROP INDEX` or `REINDEX`, for which the verdict names the concurrent form; also a `DROP INDEX CONCURRENTLY` that PostgreSQL rejects (with `CASCADE`, or naming several indexes) | `by-design` | — |
| `index-statement` | An already-concurrent maintenance statement that pg-sprite need not wrap and PostgreSQL accepts | `no-online-safety-problem` | `direct-operator` |
| `index-statement` | Cause `index-not-found`: a single-index `DROP INDEX`, plain or `CONCURRENTLY`, whose name resolves to no relation on the session `search_path`. The verdict keeps the class of the form submitted, as in the two rows above, and carries no `safer_idiom`, since there is no index to drop concurrently; a drop whose outcome was reported unknown, such as the proven drop of an unfinished partitioned build's leftover, may already have committed. For the concurrent form the class and owner still read `no-online-safety-problem` and `direct-operator`, so a consumer must read the cause before handing the statement to an operator to run | as above | as above |
| `index-statement` | Cause `relation-not-an-index`: a single-index `DROP INDEX`, plain or `CONCURRENTLY`, whose name resolves to a relation of another kind, such as a table. The verdict keeps the class of the form submitted and carries no `safer_idiom`: the name is wrong, and no form of `DROP INDEX` drops that relation. As with `index-not-found`, a consumer reads the cause, not the class and owner alone | as above | as above |
| `not-native-safe-table-too-large` | The size policy prevents a blind bounded attempt | `environmental` | — |
| `insufficient-privileges` | The connected role lacks a required grant | `environmental` | — |
| `not-native-safe-budget-exceeded` | The lock or statement budget cancels an attempt | `environmental` | — |
| `not-native-safe-rewrite-required` | The submitted form blocks the table and the planner cannot construct the required safer sequence | `capability-boundary` | — |
| `not-native-safe-rewrite-required` | A `RENAME COLUMN` or `RENAME TO` (`app-breaking-rename`): no SQL exists to substitute, and the deliberate path is the `guidance` rollout and then the statement under `--force` | `by-design` | — |
| `backend-unavailable` | The plan routes to copy-and-swap for an operation the engine does not carry yet | `capability-boundary` | — |
| `backend-unavailable` | Cause `add-column-probe-locked`: every operation the statement routes off the native path, from `migrate --alter` or a desired-state plan, is an `ADD COLUMN` whose catalog-only proof met a lock another session held, which the probe does not wait for. An add whose proof never ran, such as an `ADD COLUMN IF NOT EXISTS` of a column the table already has, does not count, since planning again changes nothing for it. Nothing executed; the same statement planned again once the lock is released can prove the add runs in place, so retrying may succeed and the engine has no capability to gain. A statement with any other off-native operation keeps the `capability-boundary` row above, and so does a desired-state plan with any later refused statement that is not such an add, since a retry would meet it again (`addColumnProbeLockedRefusal`) | `environmental` | — |
| `copy-and-swap-refused` | Cause `copy-and-swap-not-enabled`: the statement routes to copy-and-swap and the run did not open the route (`--copy-and-swap`, `CopySwapOptions.Enabled`); either front door refuses before the route's preflight runs or anything is written, after its own target resolution and planning have read the catalog (`copySwapNotEnabledRefusal`) | `capability-boundary` | — |
| `copy-and-swap-refused` | Cause `partitioned-index-rebuild`: in place of `copy-and-swap-not-enabled`, when every operation the statement or plan routes to the closed copy-and-swap route is a type change PostgreSQL relabels in place on a plain table, routed there only because a partitioned parent's partitioned index reads the column, so it would rebuild every partition's attached index under `ACCESS EXCLUSIVE` on the whole tree (`planner.Decision.RebuildsPartitionedIndexes`, in-process only). `migrate --alter` runs such a statement online when it only retypes columns and every such index is plain or unique, so the cause is minted for the rest: an index that backs a constraint or is of unknown kind, a statement with other subcommands, a resumed or forced run, and, from the online retype itself before it builds anything, a partition's index whose shape the copy cannot carry. The verdict names every partitioned index that reads the column in `partitioned_indexes`, each with its `kind` (`plain`, `unique`, or `constraint`, read from `pg_index.indisunique` and `pg_constraint.conindid`), and the detail names the path for the door that refused it: the retype as an `ALTER TABLE` of its own through `migrate --alter` when every index is plain or unique (a desired file whose plan retypes such a column runs it online too), otherwise only the locked `--force` run, or a change that keeps the values unique throughout ([limitations](limitations.md)). Minted before anything is written, by both front doors and their dry runs; a resumed stopped run keeps `copy-and-swap-not-enabled` (`partitionedIndexRebuildRefusal`) | `capability-boundary` | The online retype takes plain and unique indexes; a constraint's index it replaces cannot carry the constraint across. |
| `copy-and-swap-refused` | Cause `copy-and-swap-run-stopped`: the table has a copy-and-swap run stopped short of done (a non-terminal checkpoint row), and `migrate --alter` was given a statement other than the one the row records, compared as parsed, with no `--restart` naming the table, an index rename or blocking index statement under `--accept-blocking` included; or desired-state execution derived an empty plan for the table while the row stands, reached a reviewed plan's index drop, was given a row security file whose change runs in one transaction on the table, or derived a plan that creates the table while the row of a run on a dropped table of that name stands. A dry run, imperative or desired-state, ends in the same refusal where its apply would. `ALTER TYPE ... ADD VALUE` is exempt: it locks no table and changes nothing in a table's shape. A row this engine cannot judge (another format or phase, a store an older engine created, a store the role cannot read) holds the table the same way while the run's shadow or retained source stands in the catalog; `--restart` lifts that only for a statement that routes to copy-and-swap, whose route judges the row itself. Running anything else would change the table under the stopped run, so nothing executes; the detail names the stopped statement and its phase. Finish the run by running its statement again, which resumes it through copy-and-swap whatever it would route to against the table's shape by then; before the swap, a statement that itself routes to copy-and-swap can instead start over under `--restart`, which discards the stopped run first; or, before cutover, abandon it with `pg-sprite discard SCHEMA.TABLE`, the one way out when the table was dropped since, which the create's detail names (a `cutover` row on a dropped table is removed by hand, keeping the retained source, which may be the only copy of the rows) (`copySwapRunStoppedRefusal`) | `environmental` | The server's state has to change — the stopped run finished or discarded — not the statement or the engine. |
| `destructive-change` | Neither front door infers permission to discard live data or structure: desired-state admission refuses a destructive plan whole unless the run pins the reviewed plan's fingerprint and names the table in its own destructive acknowledgement, and `migrate --alter` refuses a statement that drops a column, constraint, or `NOT NULL` — and a `DROP INDEX` under `--accept-blocking` — until `--allow-destructive` names the table (RF-10) | `by-design` | — |
| `plan-fingerprint-mismatch` | The recomputed plan is not the reviewed plan. Cause `pinned-refused-preview`: the pin is a dry run's refused preview of the plan, so nothing changed and the plan's own fingerprint is the one to pin | `environmental` | — |
| `create-collision` | A target or claimed name is occupied at apply time by a relation or a standalone type | `environmental` | — |
| `run-lock-held` | The run was given a caller-named run lock (`--run-lock`, `Options.RunLock`) and other sessions still held its key, exclusively or shared, when the wait (`--run-lock-wait`, `RunLock.Wait`) ran out; `run_lock_holders` names them, and nothing was planned or executed (`runLockHeldRefusal`) | `environmental` | — |
| `foreign-key-refused` | The run was asked to refuse foreign keys (`--refuse-foreign-keys`, `DesiredRequest.RefuseForeignKeys`, `diffplan.Request.RefuseForeignKeys`), and the plan adds one: an `ALTER TABLE ... ADD FOREIGN KEY`, or the `CREATE TABLE` of a new table that declares one. A key the live table already has, kept as it is, and its drop are left alone; a key changed or moved to a new name plans an added key and is refused. A statement pg-sprite refuses for its own reasons keeps that reason. A file with row security is refused whole when it declares a foreign key (`RowSecurityForeignKeyVerdict`) | `project-rule` | — |
| `declarative-foreign-key` | A desired-state plan drops a foreign key it changes under the same name on a partitioned table (cause `changed-foreign-key`), drops a foreign key ahead of the one it adds or validates because it also retypes a column or drops one beside an added column that may rewrite the table (cause `column-first-foreign-key`), or drops one a desired file cannot declare: one into a schema `ForeignKeySchemas` does not list, or a key from a table to itself whose referenced columns are unique only through a standalone unique index (cause `undeclarable-foreign-key`). The run verdict carries the cause; a planned statement carries it in-process as `plan.Statement.RefusalCause` | `capability-boundary` | — |

### `unsupported-partitioned-parent`, keyed on `PartitionRefusalCause`

The five causes span three classes. [RF-6](invariants.md#refusals-and-preflight-rf) keeps the
index-build cases and the version-gated case apart in one sentence; this table agrees with it
rather than collapsing them. An importer reads the cause from the `Cause` field of
`*UnsupportedPartitionedParentError` (`errors.As`), and `PartitionRefusalCause.Class()` answers
the `class` column below as a `refusal.Class`, which converts to `verdict.Class` with a plain
conversion.

| `PartitionRefusalCause` | What the refusal says | `class` | Why |
| --- | --- | --- | --- |
| `parent-concurrent-index-build` | A `CREATE INDEX CONCURRENTLY` step reached a partitioned parent outside the partitioned index build, and PostgreSQL cannot run it on a parent | `capability-boundary` | Only a step list that bypasses the build can reach it, such as a library caller running the steps directly. A `CREATE INDEX` on a partitioned table, with or without `CONCURRENTLY`, is routed to the [partitioned index build](partitioned-index-build-design.md) by both front doors instead of refused, and the matrix marks that capability ✅. |
| `parent-blocking-index-build` | pg-sprite will not run a blocking index build on a partitioned parent as submitted | `capability-boundary` | The submitted form blocks writes to the whole tree. For a `CREATE INDEX`, the partitioned index build is the online way to run the same statement, so removing `--force` builds the index. For a lone `ALTER TABLE … ADD PRIMARY KEY` or `ADD UNIQUE`, `migrate --alter` without `--force` runs the [partitioned key build](partitioned-index-build-design.md#primary-key-and-unique-constraints) instead, and so does a desired-state plan for a key whose shape the build accepts; a desired key with a clause the build cannot carry, such as `DEFERRABLE`, is refused with `parent-concurrent-index-build`. Another index-building statement, such as an `ADD COLUMN … UNIQUE`, receives the same refusal and has no online route on a partitioned parent. The cause also arises for a step list that bypasses the build. The eligibility registry marks this cause acceptable, but `migrate --accept-blocking` does not reach it: the flag rejects `--force`, and the unforced path builds the index or key instead of refusing it. |
| `parent-index-adoption` | PostgreSQL does not support adopting an existing index as a constraint on a partitioned parent in any supported version | `by-design` | No online mechanism exists; the matrix marks it ❌. Waiting for a pg-sprite release would wait for nothing. |
| `parent-concurrent-index-drop` | PostgreSQL cannot drop an index of a partitioned table concurrently in any supported version, and a partition's own index cannot be dropped alone | `by-design` | No concurrent drop exists to wait for. The drop PostgreSQL accepts is a plain `DROP INDEX`, which takes `ACCESS EXCLUSIVE` on the parent, every partition, and every partition's index; the eligibility registry marks this cause acceptable, and `migrate --alter` runs that plain drop under `--accept-blocking` and `--allow-destructive` naming the table. `migrate --alter` mints this cause too, after reading the index's kind from the catalog, for both the plain and the `CONCURRENTLY` single-index drop; it passes only the plain form through. The cause and `AcceptedBlockingEligible` are the same for both forms, so a host cannot tell from them which form was submitted or whether it runs: the statement's `CONCURRENTLY` flag decides that, and only the plain form runs under `--accept-blocking`. A desired-state plan carries the plain drop of a partitioned table's index as its `blocking-index-drop` step, and `migrate --desired` runs it when `--accept-blocking` joins `--expect-fingerprint` and `--allow-destructive`; without it the plan's admission refusal is `destructive-change`, as before. |
| `parent-not-valid-foreign-key` | PostgreSQL before version 18 cannot add a `NOT VALID` foreign key on a partitioned table | `environmental` | The same statement, table, and pg-sprite build runs on a newer server; the action that unblocks it is a server upgrade, not an engine release. The matrix marks this row ✅ with a server-version precondition. On 14–17 a lone `ADD FOREIGN KEY` submitted without `NOT VALID` to `migrate --alter` runs as the [partitioned foreign key build](partitioned-foreign-key-design.md) instead of meeting this refusal; a submitted `NOT VALID` still meets it, and a forced run runs the plain statement as written. A foreign key a desired file adds is planned as the same build; one whose shape the build does not carry keeps its planned `NOT VALID` step and meets this refusal. |

### `copy-and-swap-refused`, keyed on `CopySwapRefusalCause`

Three causes under this reason are not preflight causes: `copy-and-swap-not-enabled` is minted by
the front doors themselves (the site-keyed row above) when the run has not opened the route,
and is raised before the preflight is reached, `partitioned-index-rebuild` is minted in its
place for a retype the route takes only because a partitioned index reads the column and the
online partitioned retype does not take, and
`copy-and-swap-run-stopped` is minted by
the front doors when a stopped run's checkpoint row keeps another statement from running. The
preflight causes follow.

The closed set is `preflight.CopySwapRefusalCauses()`, raised before the copy-and-swap route
writes anything ([ST-6](invariants.md#st-6--preflight-before-the-first-write),
[RF-1](invariants.md#refusals-and-preflight-rf), [RF-2](invariants.md#refusals-and-preflight-rf)).
`CheckCopySwapShape` raises the shape causes as an `*UnsupportedCopySwapShapeError` and
`CheckCopySwapEnvironment` raises the cluster and volume causes as a
`*CopySwapEnvironmentError`; `CopySwapRefusalCauseOf` reads the cause through either. A table
owner without `USAGE` and `CREATE` on the table's schema, which `CheckCopySwapEnvironment`
checks before the cluster and volume (`USAGE` alone for a run that only finishes a committed
swap), is no cause here: it is a `*PrivilegeError`, refused as `insufficient-privileges` like
every missing grant. So is an owner without `USAGE` there when a discard would drop a
shadow (`CheckCopySwapOwnerUsage`, which `schemachange.Runner.Discard` runs before it drops
anything). A shape
refusal reports every shape cause the table has in one refusal: its `Cause` is the first the
check decides, in the order of the table below, and its `Causes` lists all of them, each with
its detail, naming the objects behind it, and one next step. For a partition tree's root, the
causes also cover its partitions at every depth: an object defined on a partition itself (a
trigger, rule, foreign key, view, publication, subscription, or dependent) is named with the
partition it is on, and a leaf's `UNLOGGED`, and the replica identity or `FORCE ROW LEVEL
SECURITY` of a partition at any level, leaf or partitioned, is judged as the root's is, naming
the partition: PostgreSQL does not carry either setting from a partitioned table to its
partitions, so the replica identity next step names an `ALTER TABLE` for each table it is on.
A partition another role owns is named with its owner. What PostgreSQL clones onto every partition from the
root, such as a row trigger or a foreign key, is named once, as the root's; so is a foreign key
from a partitioned table, which its partitions' clones do not repeat. `CheckCopySwapTree`, which
proves a tree's root for the per-partition copy-and-swap flow that is being built, raises the same causes
less `copy-and-swap-partitioned`, and sizes the disk headroom over every partition; no route
calls it yet. An
environment refusal also carries the typed `CopySwapSetting` the operator must change
(`wal_level`, or `rds.logical_replication` where the server defines that parameter;
`max_replication_slots` or `max_wal_senders`; none for disk), so an adapter never parses
the prose detail to learn which knob to turn.

An adapter that calls `schemachange.CheckCopySwap` or `preflight.CheckCopySwap`, which both
fold the privilege, shape, statistics access, and environment checks into one call, sees refusals
from all four in that order, and must read each in its own vocabulary — `CopySwapRefusalCauseOf` answers
only for the shape and environment refusals:

| Outcome of `schemachange.CheckCopySwap` or `preflight.CheckCopySwap` | How to read it | What it means |
| --- | --- | --- |
| `*PrivilegeError` | `errors.As`; `Grant` is the exact statement to run | The engine role lacks the copy-and-swap tier against this table, or (for a run that decodes WAL) replication access, or the table's owner, which the swap runs as, cannot rename one of the table's extended-statistics objects: it does not own the object, or lacks `USAGE` or `CREATE` on the object's schema. The privilege refusal is raised before any shape read, the statistics one after the shape check and before any cluster read, and not for a run that only finishes a committed swap. |
| `*UnsupportedCopySwapShapeError` | `CopySwapRefusalCauseOf` → a shape cause from the table below | The table's shape is outside what the route supports. |
| `*CopySwapEnvironmentError` | `CopySwapRefusalCauseOf` → a cluster or volume cause from the table below, plus `Setting`, and for a measured disk refusal `FreeDiskBytes`, `RequiredShadowBytes` (the space required for the shadow, twice the table), and `SlotLagCeilingBytes` (the effective ceiling for a run that decodes WAL, even when the shadow alone does not fit; zero only for a quiesced run), and for a resumed run `HeldShadowBytes` and `HeldWALBytes` (the shadow already built and the WAL the stopped run's slot already retains, as the server measured them, each capped at the requirement it is taken from and zero for a fresh run; the space refused for is `RequiredShadowBytes − HeldShadowBytes + SlotLagCeilingBytes − HeldWALBytes`) | The cluster or the volume cannot carry the run. |
| `ErrCopySwapProofMismatch` | `errors.Is` | The proofs handed in do not fit together: a shape minted for another database or dropped relation, or a decoding run on a shape whose privilege proof did not verify replication access. An adapter that calls the fold never produces this. |
| `schemachange.ErrInvalidOptions` | `errors.Is` | `schemachange.CheckCopySwap` only: the start was neither `CopySwapResume` nor `CopySwapRestart`, or a resume was given no checkpoint store. A defect in the caller; nothing was read. |
| any other error | wrapped query error | A catalog read failed, or, for `schemachange.CheckCopySwap` on a resume, the read of the table's checkpoint row did; retry or surface it as an engine failure. |

`CopySwapRefusalCause.Class()` answers the `class` column below as a `refusal.Class`, which
converts to `verdict.Class` with a plain conversion. The imperative front door carries every
one of these causes on a verdict under the single reason `copy-and-swap-refused`: the verdict's
`cause` is the preflight cause unchanged, so an adapter that switches on this table's first
column reads the same token off the verdict, and its `class` is the class fixed here
(`pkg/migrate/copy_swap_refusal.go`, pinned against this closed set by the registry's
completeness test). A shape refusal's verdict also carries `causes`: every shape cause, the
verdict's own `cause` first, each with its `cause`, `class`, `detail`, and `next_step`, so a
table with several shapes outside the route has all of them reported by one run. `class` and `cause` stay
the first cause's, so a consumer that reads only those is unchanged, and they stay the verdict's
routing authority; `causes` is for showing each cause. The shape check decides the replica identity
last, so the verdict's class is `environmental` only when a `NOTHING` replica identity is the table's
one cause, never while a capability boundary is listed beside it. A desired-state plan the
preflight refuses whole at admission for its table's shape (`migrate --desired`, its
`--dry-run` for a table in a partition or inheritance tree, and `migrate.RunDesired`) carries
the same `causes` on its result, in the same shape, and so does a desired result whose
statement the preflight refused for its shape during execution. On a live run (one that
decodes WAL, which every desired-state run is), both front doors, and their dry runs, follow
the shape causes with the environment causes
`preflight.PreviewCopySwapEnvironment` finds, each marked `"advisory": true`: the
`copy-and-swap-logical-decoding-unavailable`, `copy-and-swap-slot-collision`, and
`copy-and-swap-slot-headroom` facts, read from settings and the replication views without
the shape proof and without a lock on the table. `copy-and-swap-slot-headroom` can appear
twice, once for `max_replication_slots` and once for `max_wal_senders`. Disk headroom is not
previewed: its reads lock the table and a stopped run's shadow. An advisory cause decided
nothing; `CheckCopySwapEnvironment` decides the environment once the shape passes. A
consumer that acts on causes skips the advisory ones or shows them as a heads-up.

| `CopySwapRefusalCause` | What the refusal says | `class` | Why |
| --- | --- | --- | --- |
| `copy-and-swap-pk-unsupported` | The table has no single non-deferrable `smallint`, `integer`, or `bigint` primary-key column for the chunker to range over and the buffer to key on | `capability-boundary` | Wider key shapes are a planned engine capability ([D4](copy-and-swap-design.md#d4--restrict-the-chunk-key-to-one-integer-family-primary-key)). Until then, a table with no primary key can add one online as [primary-keys.md](primary-keys.md#add-a-primary-key-online) shows, and its verdict carries `guidance` [`add-integer-primary-key`](suggest-report.md#add-integer-primary-key) to say so; a table whose key is `uuid`, text, composite, or `DEFERRABLE` has no online route today ([primary-keys.md](primary-keys.md#tables-with-a-uuid-text-composite-or-deferrable-key)), so its verdict carries no `guidance`. |
| `copy-and-swap-replica-identity` | The table's replica identity is `NOTHING`; `DEFAULT` or `FULL` is required | `environmental` | The same table is admitted after `ALTER TABLE … REPLICA IDENTITY DEFAULT` or `FULL`; the action that unblocks it is a catalog change, not an engine release, and since `NOTHING` gives decoders no old key at all, adding one takes nothing from another consumer. |
| `copy-and-swap-replica-identity-index` | The table's replica identity is a named index (the detail names it); `DEFAULT` or `FULL` is required | `capability-boundary` | The index is the old-row key every logical decoding consumer of the table receives, so switching it is the table's design, not a setting the refusal can take for granted; decoding through an index identity is a planned capability. The next step says to switch to `DEFAULT` only when no other consumer relies on the index. |
| `copy-and-swap-foreign-keys` | A foreign key references the table or leaves it | `capability-boundary` | An OID-bound dependent the rename swap would strand on the old table; re-pointing it is a planned capability. |
| `copy-and-swap-triggers` | The table has a user trigger or a rewrite rule | `capability-boundary` | As above. |
| `copy-and-swap-partitioned` | The table is a partitioned parent, a partition, or part of an inheritance tree | `capability-boundary` | The per-partition copy-and-swap flow is a planned capability. It stays the primary cause of every tree member, so the verdict's top-level `class` is `capability-boundary` even when a `by-design` tree cause below rides beside it: a consumer that routes a partitioned table on class reads `causes[]`, where a `by-design` cause means the tree never takes this route. A tree's refusal lists up to three tree-shape causes beside this one. |
| `copy-and-swap-partition-target` | The table is a partition, at any depth; the detail names the root of its tree | `by-design` | A partition's shape is bound by its parent's partition key and the rows routed to it, so a partition tree is rebuilt from its root and never from one of its partitions; the detail names the root, and the next step points at another way, since the route refuses the root's tree too. Reported beside `copy-and-swap-partitioned`, and followed by the two causes below when the root's tree has them, so the first refusal already says whether the root would be refused as well. |
| `copy-and-swap-partition-foreign` | A partition in the table's tree, read from its root at any depth, is a foreign table; the detail names each | `by-design` | Its rows live on another server, so the copy cannot write them into a shadow and the swap cannot rename the partition locally. Reported beside `copy-and-swap-partitioned`. |
| `copy-and-swap-partition-schema` | A partition in the table's tree, read from its root at any depth, is in another schema than the root's; the detail names each | `capability-boundary` | The tree's shadow is built in the root's schema, which needs `CREATE` on that one schema; placing shadow partitions in other schemas is a later extension. Reported beside `copy-and-swap-partitioned`. |
| `copy-and-swap-partition-owner` | A partition in the table's tree, read from its root at any depth, is owned by another role than the root; the detail names each with its owner | `environmental` | The copy reads every partition as the table's owner, and the shadow tree the swap puts in place has that one owner, so another owner would neither let the copy read the partition nor survive the swap. `CheckCopySwapTree`, which no route calls yet, admits the same tree once the operator makes the table's owner the partition's (`ALTER TABLE ... OWNER TO`). Reported beside `copy-and-swap-partitioned`. |
| `copy-and-swap-unlogged` | The table is UNLOGGED, while the shadow would be permanent | `capability-boundary` | Preserving persistence requires an explicit shadow-creation path. |
| `copy-and-swap-force-rls` | The table has `FORCE ROW LEVEL SECURITY`, so the owner-run copier would be filtered reading the source and rejected filling the policy-carrying shadow | `capability-boundary` | Copying under a `BYPASSRLS` role or deferring the policies to cutover is a planned capability; either needs a decision the engine has not made. |
| `copy-and-swap-dependent-views` | A view or materialized view selects from the table | `capability-boundary` | The view's rewrite rule is bound to the table's OID and would keep reading the retained old table after the swap; recreating dependents at cutover is a planned capability. |
| `copy-and-swap-publication-member` | A publication other than the engine's own for this table publishes it, whether by explicit membership, `FOR ALL TABLES`, or `FOR TABLES IN SCHEMA` | `capability-boundary` | Explicit membership is bound to the table's OID, so subscribers would keep following the old table; a database- or schema-scoped publication would publish the shadow's copy writes to subscribers that have no such relation. Re-adding the swapped-in table, or excluding the shadow, under the publication's lock is a planned capability. |
| `copy-and-swap-subscription-target` | A subscription on this database applies changes into the table | `capability-boundary` | The subscription binds the table by OID; after the swap its apply worker finds no state for the new relation and skips its changes without an error. Re-pointing the subscription at cutover is a planned capability. |
| `copy-and-swap-dependents` | An object none of the causes above name depends on the table's OID or its row type: a rule on another table writing into it, a SQL-standard function body reading it, a policy on another table consulting it, a column of its row type | `capability-boundary` | The swap carries none of them to the new table, so each would follow the retained old table ([RF-2](invariants.md#refusals-and-preflight-rf)); recreating or re-pointing them at cutover is a planned capability. |
| `copy-and-swap-logical-decoding-unavailable` | A run that decodes WAL needs `wal_level = logical`, and the server reports another level. The refusal names `rds.logical_replication = 1` on Aurora and RDS, where the server defines that parameter and `wal_level` follows it, and `wal_level` on every other server; a managed service other than RDS that drives `wal_level` from a switch of its own is not detected, so the operator maps `wal_level` to that switch | `environmental` | The same table is admitted after the static setting is changed and the server restarted; a quiesced run on the same server is admitted as is. |
| `copy-and-swap-slot-collision` | A run that decodes WAL derives its slot name from the target, and a replication slot of that name already exists for another database or as a physical slot | `environmental` | Slot names are cluster-wide, so the route can neither share nor drop a slot it does not own ([D11](copy-and-swap-design.md#d11--bound-and-reap-logical-decoding-state)); the operator renames or drops the foreign slot, and no setting is named. |
| `copy-and-swap-slot-headroom` | A run that decodes WAL needs one free replication slot (none for a resume whose own slot still stands) and two free WAL senders, one for the slot's snapshot connection and one for the decoding stream, and `max_replication_slots` or `max_wal_senders` cannot supply them. A resume that only finishes a committed swap needs no free slot, and one free WAL sender while its slot stands, to drop it; `max_wal_senders` is the only setting that can refuse it | `environmental` | For a run that copies: dropping a stale slot or raising the setting admits the same run; nothing about the table changes. A `pgsprite_` slot belongs to a stopped run: resume that run, which needs no free slot, or discard it with `pg-sprite discard SCHEMA.TABLE` rather than dropping the slot by hand. For a finish: free a WAL sender (end an idle replication connection) or raise `max_wal_senders`, then run it again. |
| `copy-and-swap-disk-headroom` | The free space the caller measured on the database volume is below the shadow copy's headroom, a fixed multiple of the table's total size (plus the slot lag ceiling for a live run), less what a stopped run being resumed already holds of each, or was not measured at all | `environmental` | Freeing or adding space admits the same run. An unmeasured volume is refused rather than assumed sufficient, because the shadow and retained old table would otherwise fill it mid-copy. |

### Shadow operation refusals, keyed on `RefusalCause`

The closed set is `schemachange.RefusalCauses()`, carried by the `*schemachange.RefusalError`
that `BuildShadow`, `InspectShadow`, `DropShadow`, `GateCutover`, `Cutover`, `InspectSwapped`,
`DropOldTable`, `InspectResume`, and `Reconciler.Reconcile` return; `schemachange.RefusalCauseOf`
reads it through wrapping. Every one of these refusals is fail-closed under
`ErrInvariantViolation` ([SAFETY.md](../SAFETY.md#rules-inside-the-core)): the sentinel is the
mechanism that stops the operation, and the cause is what tells the importer which way to
react. Only the causes that mean the caller handed the engine an incoherent input, or that the
engine's own write did not take, are `invariant-violation`; four, `shadow-statement-conversion`,
`shadow-statement-readd`, `shadow-statement-new-column`, and `shadow-statement-new-sequence`, are
`capability-boundary`, since each describes a statement the engine declines to carry rather than
a fault; the rest describe a lock, a proof, or a relation whose state moved under the operation,
and the importer retries, re-plans, or cleans up.
`RefusalCause.Class()` answers the `class` column below as a `refusal.Class` (`pkg/refusal`,
the core's declaration of the classes the cause tables in this document use), so an importer
triages on the class without reading the cause's text, and a periphery adapter converts it to
`verdict.Class` with a plain conversion, since the verdict declares its tokens from the same
constants. The class is triage, not the action: an `environmental` cause such as
`cutover-outcome-ambiguous` or `shadow-foreign-relation` is resolved by an operator reading the
catalog, as its *Why* says, and no class licenses an automatic retry on its own. The imperative
front door carries these causes on a verdict under the same `copy-and-swap-refused` reason as
the preflight causes above: the verdict's `cause` is the shadow cause unchanged and its `class`
is `RefusalCause.Class()` converted by token (`pkg/migrate/copy_swap_refusal.go`).

| `RefusalCause` | What the refusal says | `class` | Why |
| --- | --- | --- | --- |
| `shadow-lock-unproven` | The operation was handed no table lock session, or one whose proof is empty or names a different table ([LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table)) | `invariant-violation` | A caller passed a lock that cannot cover this table; no retry against the server changes that. |
| `shadow-lock-lost` | The table lock session reported that it lost the lock, before or during the operation ([LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table)) | `environmental` | The operation's transaction is aborted and nothing is written; re-acquire the lock and repeat. |
| `shadow-lock-held-elsewhere` | `pg_locks` shows the table lock granted to a backend other than the lock session's own ([LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table)) | `environmental` | Another engine instance holds the table; this one yields and the operator decides which run continues. This cause comes back as a `refused` verdict with a nil error; when the verifier or the checkpoint store notices the loss first, the same stop is instead a `failed` verdict coded `invariant-violation`. Either way automation does not retry it, whatever the class says; once the operator has ended the other holder or let it finish, running the same statement again resumes from the checkpoint row, and a rerun while the holder lives is refused `table-lock-held` naming its backend. A session only waiting on the key in `pg_locks` (`granted = false`) is not a holder and does not cause this refusal. |
| `shadow-lock-unconfirmed` | `pg_locks` shows no session holding the table lock, although the lock session has not reported loss ([LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table)) | `environmental` | The lock is gone from the server's point of view before the session noticed; re-acquire and repeat. On a run's first working transaction, with the lock session still healthy, it is a wiring error instead — the lock session and the pool reach different databases — and re-acquiring refuses the same way; escalate it. |
| `shadow-proof-empty` | The copy-and-swap target proof is the zero value ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `invariant-violation` | Only the shape check mints a populated proof; a zero one was constructed, not earned. |
| `shadow-source-shape` | The source's catalog is outside the shape the proof admits: an identity column without an internally owned sequence, or a replica identity other than `DEFAULT` or `FULL` ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `environmental` | The catalog changed after preflight admitted the table; re-run preflight against the table as it is now. |
| `shadow-statement-target` | The gated statement is not an `ALTER TABLE` on the proven table, or its retargeted form does not name the shadow with the same operations ([ST-7](invariants.md#st-7--the-executor-runs-exactly-the-statement-that-was-gated)) | `invariant-violation` | The caller gated one statement and handed the build another; the pairing is the caller's, not the server's. |
| `shadow-statement-conversion` | The gated statement retypes a column with a `USING` expression the copy cannot carry as written: the deparser cannot prove it rendered the expression faithfully, the expression refers to any column but the one it retypes (another column, a table-qualified name, or a whole-row `t.*`) — the catch-up converts one column value at a time and has no neighbouring column to hand it — the statement retypes the same column twice, the expression converts the primary key, whose values the copy's chunk ranges, watermark, and resume clear are expressed in, or the server does not classify the expression as `IMMUTABLE` — it reads the clock, the session, or a setting, or calls a `STABLE` or `VOLATILE` function — so the copy's evaluation, the verifier's recopy, and the catch-up's flush of the same source value need not agree ([ST-7](invariants.md#st-7--the-executor-runs-exactly-the-statement-that-was-gated)) | `capability-boundary` | The engine has no proof it would reproduce the conversion, so it refuses before any shadow is committed: the parse-level refusals before the build's transaction opens, the immutability refusal inside it, by trying the expression as a stored generated column's expression on the empty shadow and rolling the attempt back, so the build rolls back with it. Rewrite the expression in terms of the retyped column alone and of immutable functions, or retype the key without `USING` so the server's assignment cast converts it. `CauseStatementConversion` is the branch point a caller matches on; the sentinel wrapped for `errors.Is` refines which rule refused — `statement.ErrConversionRendering`, `ErrConversionForeignColumn`, or `ErrConversionRepeated` from the parse boundary, `schemachange.ErrConversionNotImmutable` from the build's probe. The message names the column, the expression's text, and the rewrite; the cause carries none of them. |
| `shadow-owner-mismatch` | The shadow the build created is not owned by the source's owner ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `environmental` | The owner the proof carries is no longer the owner the catalog reports; the shadow is dropped and preflight re-run. |
| `shadow-foreign-relation` | The relation wearing the shadow's name is not a plain table owned by the source's owner, or, for a `Runner.DiscardGone` of a table dropped after its run stopped, not the relation the checkpoint row's proof records by OID and owner ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `environmental` | The engine did not build it and will not touch it; an operator removes or renames the relation. |
| `shadow-grants-differ` | The shadow's grants still differ from the source's after the build synchronised them ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `invariant-violation` | The build wrote the grants under the table lock and read back something else; that is the engine's write, not the environment. |
| `shadow-identity-handoff` | A source identity column the change kept on the shadow does not carry `DEFAULT nextval(<source sequence>)` there, or the shadow declares an identity of its own that the build or inspection has not already refused as `shadow-statement-new-sequence`, which runs first and catches any identity or sequence the statement declared ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `environmental` | The change itself, or a later edit to the shadow, replaced the handoff; change the statement or drop the shadow and rebuild. |
| `shadow-statement-readd` | The gated statement drops a column and adds one under the same name that the copy cannot fill: the primary key, whose values the copy's chunk ranges and watermark are expressed in; a source identity column, whose sequence is handed only to the same column kept on the shadow; or a column that refuses NULL — by its own `NOT NULL` or a domain's, including a domain its type is built on — with no default of its own, no default on its type, no generation expression, and no identity, so the first chunk would have no value to give it ([ST-11](invariants.md#st-11--the-shadow-takes-a-columns-values-only-from-the-same-source-column)) | `capability-boundary` | A re-added column is a new column that takes its default, never the dropped column's values, and these three have no default to take or are the key the copy is driven by. The build refuses inside its own transaction, after the statement has run on the empty shadow and its column positions have been read, so nothing is committed and no checkpoint row is written. Re-plan the statement rather than retry it; the remedy depends on the column. A primary key is refused whatever the new column declares — a default does not lift it — so change the key in place with `ALTER COLUMN TYPE`. A source identity column is refused whatever the new column declares too: drop it in one schema change and add the new column in the next. For any other column, give the re-added column a default (its own, or its domain's). A nullable, defaulted, or generated re-add builds and runs; a re-add declared as an identity or `serial` is refused by the next check, `shadow-statement-new-sequence`, as any new identity or sequence-owned column through copy-and-swap is. The message names the column and the remedy; the cause carries no column. |
| `shadow-statement-new-column` | The gated statement leaves the shadow with a column the copy cannot fill, or without the column the copy is keyed on: a new column — added beside the other changes, not re-added under a dropped column's name — that refuses NULL, by its own `NOT NULL` or a domain's, including a domain its type is built on, with no default of its own, no default on its type, no generation expression, and no identity, so the first chunk would have no value to give it; or the source's primary key missing from the shadow's kept columns — dropped outright, or replaced by a key under a new name — so no chunk range, watermark, or streamed change can name it there ([ST-11](invariants.md#st-11--the-shadow-takes-a-columns-values-only-from-the-same-source-column)) | `capability-boundary` | The copy list names only the source columns the shadow kept as the same column; every other shadow column is a new column that takes its default on every copied row, and these two shapes have no default to take or are the key the copy is driven by. The build refuses inside its own transaction, after the statement has run on the empty shadow and both relations' column positions have been read, so nothing is committed and no checkpoint row is written — the alternative was the first chunk's `not_null_violation`, a data fault that abandons a committed shadow. Re-plan the statement rather than retry it. A missing primary key is refused whatever the new key declares, because the key column must stay for the copy: to retype the key, change it in place with `ALTER COLUMN TYPE`; to drop it, run the drop as its own schema change. For a new column, give it a default (its own, or its domain's), or add it nullable or with a default in its own schema change, fill it, then `SET NOT NULL`. A nullable, defaulted, or generated new column builds and runs; a new column declared as an identity or `serial` is fillable and is refused by the next check, `shadow-statement-new-sequence`. A dropped column re-added under its own name is refused before this check as `shadow-statement-readd`. The message names the column and the remedy; the cause carries no column. |
| `shadow-statement-new-sequence` | The gated statement gives the shadow an identity column, or a column owning a sequence (`serial`), that the source does not have: a new column declared so, a kept column given `ADD GENERATED … AS IDENTITY`, or a dropped column re-added as one ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `capability-boundary` | The swap carries only the source's sequences to the live table, re-owning each by the shadow column that kept its source column's name; a sequence the statement minted on the shadow has no source counterpart to carry, so the swap's catalog re-read would stop on it after the whole copy. The build refuses inside its own transaction instead, after the statement has run on the empty shadow and the shadow's columns and `pg_depend` ownership edges have been read, so nothing is committed and no checkpoint row is written. The source's own serial and identity columns do not trip the check: the shadow draws them from the source's sequences without owning them until the swap. Declare the column plain in this schema change. The identity or sequence is then added outside the online route, which runs neither: for an identity, fill the column and set it `NOT NULL`, then run `ALTER COLUMN … ADD GENERATED … AS IDENTITY` directly; for a sequence, run `CREATE SEQUENCE … OWNED BY` and `ALTER COLUMN … SET DEFAULT nextval(…)` directly. A resume runs the same check on the shadow it inspects. The message names the column and the remedy; the cause carries no column. |
| `shadow-partition-local` | A partition of the tree a shadow tree mirrors carries something of its own that creating its shadow partition under the shadow parent would not reproduce: an index or `CHECK` constraint defined on that partition alone, a column default, `NOT NULL`, column storage, or column compression its parent does not have, storage parameters on it or its TOAST table, another tablespace than its parent's, row-level security, an owner other than the root's, a comment on it or one of its columns, a replica identity other than `DEFAULT`, a column statistics target, an extended statistics object, or grants on it or its columns that differ from its shadow partition's ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `capability-boundary` | The shadow tree is built from the parent down, so each shadow partition has exactly what its parent gives it, and the swap would put that partition where one with more stood. These are the kinds the build checks. It refuses every kind but grants inside its own transaction before it creates anything; it compares each partition's effective grants with its shadow partition's after creating the tree, so a schema's default privileges, which give both the same grants, do not refuse, and that refusal rolls the creates back with the transaction. Either way nothing is committed. Give the root what the partitions carry, or remove it from them, then run the schema change again; mirroring each kind of partition-local object is a later extension. The message names the first few partitions and what each carries, then how many more there are. |
| `cutover-unverified` | The cutover gate was handed an empty built-shadow or verified-shadow proof, two proofs naming different relations or different relation OIDs (a shadow rebuilt under the same name after the checksum ran), a verified watermark that does not cover the whole key space, or a verified-shadow proof that leaves more keys for the swap to compare than a live pass may leave (`checksum.MaxCarryKeys`) ([CO-1](invariants.md#co-1--the-checksum-gate-is-non-skippable)) | `invariant-violation` | Only the copier and verifier mint those proofs for the same table; a caller that reaches the gate without them skipped the checksum, which no retry corrects. |
| `cutover-undrained` | The cutover was handed a verified-shadow proof a live pass minted — the shadow equal to the source as of a position the stream had reached, with every change since still in the stream — and no drain to apply those changes under the swap lock ([CO-1](invariants.md#co-1--the-checksum-gate-is-non-skippable)) | `invariant-violation` | Pass a `DrainFunc` that applies the stream through the final position under the swap lock, or stop the stream and re-verify with a quiesced `Check`; the proof is sound, the hand-off to the swap is not. |
| `cutover-drain-deferred` | The shadow refused a batch the swap's drain had to apply under the swap lock: a unique-key move among the changes committed since the live verification pass that cannot be ordered into the shadow, with no copy left to change the outcome ([CO-6](invariants.md#co-6--unique-secondary-key-moves-must-converge-postgresql-specific-gap)) | `environmental` | The swap transaction is rolled back and the source stays live; the row is left in `cutover` with the position the drain reopened from, so a resume drains the same changes again once the rows the move touched have settled. A move the shadow cannot ever order is re-planned. |
| `cutover-carried-diverged` | A key the live verification pass left for the swap to compare — one that changed between every two of the pass's rereads — still differed between the source and the shadow under the swap lock, after the drain had applied every change committed before the lock ([CO-1](invariants.md#co-1--the-checksum-gate-is-non-skippable)) | `invariant-violation` | No writer can reach either relation under that lock and the stream has been applied to its end, so the difference is one the stream did not carry: a defect in the copy or the apply, not a row still moving. The swap transaction is rolled back and the source stays live, with the row left in `cutover`. Stop and report; a retried run verifies again and meets the same rows — as a divergence once they hold still, as this refusal while they do not — so starting over is the remedy. A host does not retry this refusal unattended: each retry pays for another verification pass and another swap lock with its drain before it is refused again. |
| `cutover-unfenced` | The quiesced `Runner`'s swap, under its `ACCESS EXCLUSIVE` lock, did not find the engine's write fence on the source enabled `ALWAYS`: the trigger was disabled, dropped, or replaced by one of another shape — a `WHEN` condition, an `UPDATE OF` column list, arguments, or deferral — since the run installed it ([CO-1](invariants.md#co-1--the-checksum-gate-is-non-skippable)) | `environmental` | Something other than the engine changed the source's triggers under the run, so a write may have reached it after the verification pass. The swap rolled back and nothing is swapped; the next `Run` installs the fence again, verifies again, and swaps, and a write that did land makes that pass stop on a divergence. |
| `cutover-relation-replaced` | The source or the shadow under its name is no longer the relation the build proved: its OID moved; or, after the swap, the derived `_old` name is borne by a relation other than the source the swap retained, or by nothing while the retained source still exists under another name; or, for `Runner.Discard`, the table's name is borne by nothing (wrapping `preflight.ErrTableNotFound`) or by a relation other than the one the shape was proven on, read under the table lock before anything is dropped ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `environmental` | The proof describes a table that no longer exists; before the swap, drop the shadow and start the change over from preflight; after it, an operator reads the catalog to learn what took the `_old` name, or where the retained source went, before anything is dropped. A discard proves the name again, which `Runner.DiscardByName` does itself once. |
| `cutover-schema-drift` | The source's or the shadow's introspected model no longer matches the fingerprint the build recorded: a column, constraint, index, storage parameter, or column-owned sequence declaration changed since ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `environmental` | Someone changed a table under the run; the shadow no longer embodies the gated statement against this source, so the run cannot go on: a rerun of the same statement is refused as `resume-source-changed` (the source changed) or `resume-row-mismatch` (the shadow did). From `Runner.Run` the error also carries a `*StandingRunError` (`errors.As`) naming the shadow, the write fence or the slot and publication, and the row's phase that the stop leaves; start over with a restart (`--restart SCHEMA.TABLE`, `RunOptions.Restart`) or abandon the run (`pg-sprite discard SCHEMA.TABLE`, `Runner.Discard`). |
| `cutover-fidelity-drift` | The source's or the shadow's owner, grants, policies, comment, replica identity, per-column or extended statistics targets, unvalidated checks, or identity columns and their sequences no longer match the snapshot the build recorded, or the source's grants no longer match the shadow's ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `environmental` | The metadata the swap would carry forward moved after it was copied; re-synchronising it under the lock is a planned capability, and until then the shadow is rebuilt. From `Runner.Run` the error carries a `*StandingRunError` as `cutover-schema-drift`'s does, and the same restart or discard is the way past it. |
| `cutover-index-invalid` | A shadow index is marked invalid in `pg_index`, so the swap would put an index the planner never uses under the user's name ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `environmental` | A concurrent build on the shadow failed or was cancelled; reindex or rebuild the index and gate again. |
| `cutover-name-taken` | A name cutover must assign is already worn: a derived `_old` name by a relation in the table's schema or by a statistics object in the schema the object it names lives in, the shadow name of a statistics copy the swap moves into another schema by an object already there, or a source dependent's name by a shadow constraint that is not the one being renamed to it ([ST-5](invariants.md#st-5--the-swap-is-gated-on-a-fidelity-checklist-not-just-the-checksum)) | `environmental` | A leftover from an earlier run, or a constraint the gated statement named after a source index, occupies the name; an operator removes or renames it and gates again. |
| `cutover-swap-mismatch` | The catalog re-read inside the swap transaction, after the renames and handoffs, does not show the shadow under the source's name, the source under its `_old` name, every paired dependent under its new name, or the live table's sequences and identity columns as the source had them; or, on a resume, the live or the old table is owned by a role other than the one the build recorded, or an identity column the swap recreated is missing from the live table, generated differently, or drawing from another sequence ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `invariant-violation` | The swap's own statements produced a catalog other than the one they were written to produce, so the transaction is rolled back and nothing is swapped; on a resume, the live table is not the one the swap left, and an operator reads the catalog before anything is dropped. |
| `cutover-outcome-ambiguous` | After a failed swap attempt or on a resume, the source's name is borne by neither the source nor the shadow the build proved, or the attempt's backend did not exit within the attempt's own `lock_timeout` plus `statement_timeout` so the catalog could not yet be trusted to show the outcome, or the catalog read that follows failed or did not finish within that same bound, or a `Runner.DiscardGone` met a `cutover` row while no relation bears the source's name at all ([LK-4](invariants.md#lk-4--an-ambiguous-cutover-outcome-is-resolved-by-inspection-never-assumed)) | `environmental` | Something other than the engine renamed or dropped a table under the run, or a `COMMIT` is still deciding on the server; an operator reads the catalog to learn which relation is live before anything is retried or dropped. |
| `resume-row-terminal` | The checkpoint row handed to a resume is in a terminal phase — the run it records is done or failed — so there is nothing to resume or reconcile ([ST-4](invariants.md#st-4--slot-loss-is-a-modeled-state-transition-not-a-crash)) | `invariant-violation` | A caller asked to continue a run that has already ended; the row is read, not resumed, and a new run starts fresh. |
| `resume-row-cutover` | The checkpoint row handed to a resume or a reconcile is in the `cutover` phase: a swap attempt was underway when the run stopped, and whether it committed is written in the catalog, not in the row ([LK-4](invariants.md#lk-4--an-ambiguous-cutover-outcome-is-resolved-by-inspection-never-assumed)) | `invariant-violation` | A caller asked to resume past a swap whose outcome it has not read; `InspectSwapped` answers it — the shadow bears the source's name and the change is complete, or `ErrNotSwapped` and the resume runs `Cutover` — and nothing is reconciled either way, since a recopy into the shadow's name after a committed swap would write over the live table. |
| `restart-swap-committed` | A `Runner` asked to start over (`RunOptions.Restart`), or to discard a run (`Runner.Discard`), met a `cutover` row whose swap the catalog shows committed: the shadow already bears the source's name, so there is nothing to discard and the change is past the point of starting over ([LK-4](invariants.md#lk-4--an-ambiguous-cutover-outcome-is-resolved-by-inspection-never-assumed)) | `environmental` | The operator asked to discard a run that has already swapped; the row is left as found, and a run of the same statement without the restart finishes it — drops the slot of a live run, drops or keeps the retained source, and writes the row done. Nothing is written by the refusal. |
| `finish-admission-stale` | A `Runner` was handed a target the environment check admitted only to finish a stopped run whose swap committed (`CopySwapTarget.FinishesCommittedSwap`, asked for no disk space), and the row it read under its table lock asks for more: no row, a `done` row it would replace, a row it would discard for a restart, or a row whose swap has not committed ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `environmental` | The row moved between the check and the run: another run finished it, or it was deleted or replaced. The run would build a shadow or resume a copy on a volume never measured for one, so nothing is written; check the environment again (`CheckCopySwap`) and run on the target it returns. |
| `resume-row-mismatch` | The checkpoint row handed to a resume does not describe the proven target and built shadow: it is keyed on another table, names another shadow or a slot other than the target's derived name, carries a shadow fingerprint other than the one the shadow under its name re-derives (a row whose shadow fingerprint matches and whose source fingerprint alone differs is `resume-source-changed`), carries a shadow proof that is missing, does not decode, or differs from the proof the shadow under its name re-derives (except a proof that carries a conversion fingerprint and differs in that alone, which is `copy-conversion-drift`, and one that differs in the source's fidelity snapshot or source relation alone, which is `resume-source-changed`), or (from the quiesced `Runner`) records no statement or a statement that, compared as parsed, is not the one `Run` was given ([ST-2](invariants.md#st-2--an-incompatible-checkpoint-is-distinguishable-from-a-transient-read-error)) | `invariant-violation` | A caller paired a row with a target or shadow it was not written for; no retry against the server changes that. When the row names the shadow under the derived name and that shadow changed since the build (its fingerprint or its proof), the error from `Runner.Run` or `Reconcile` also carries a `*StandingRunError` (`errors.As`) naming the shadow, the write fence or the slot and publication, and the row's phase, which stand until the run is started over (`--restart SCHEMA.TABLE`, `RunOptions.Restart`) or abandoned (`pg-sprite discard SCHEMA.TABLE`, `Runner.Discard`). A row for another table, naming another shadow or slot, or refused before its shadow is inspected carries none. |
| `resume-source-changed` | The checkpoint row handed to a `Runner` resume or a `Reconcile` still describes the shadow under its name — its shadow fingerprint matches — but the source no longer matches what the row recorded of it: another relation now bears its name with the same model (the table was dropped and created again, as a restore from a dump does), its introspected model differs from the source fingerprint (a column, constraint, index, storage parameter, or column-owned sequence declaration was added, dropped, or changed), or its owner, grants, policies, comment, or other metadata differ from the source's fidelity snapshot in the row's proof, since the build ([ST-2](invariants.md#st-2--an-incompatible-checkpoint-is-distinguishable-from-a-transient-read-error)) | `environmental` | Someone changed the source by hand while the run was stopped, or during the run that stopped at `cutover-schema-drift` or `cutover-fidelity-drift`; the shadow no longer embodies the statement against this source, so the run cannot resume, and no retry changes that. The refusal writes nothing and wraps a `*StandingRunError` (`errors.As`) naming the shadow, the write fence or the slot and publication, and the row's phase, all of which stand until the run is started over with a restart (`--restart SCHEMA.TABLE`, `RunOptions.Restart`), which builds a fresh shadow from the source as it is now and so keeps the change made by hand, or abandoned (`pg-sprite discard SCHEMA.TABLE`, `Runner.Discard`). A slot retains WAL for as long as it stands. A discard of a table no name binds (`Runner.DiscardGone`) refuses with the same cause, dropping nothing, when the source, by the OID the row's proof records, stands under another name: the table was renamed or moved, not dropped, and an offline run's write fence is still on it. Rename it back and discard it as a table that exists. |
| `resume-row-decoding` | The checkpoint row handed to a `Runner` is one neither kind of run writes: it names a slot without a publication or a publication without a slot, or it names neither and is in `catching_up` or `reconciling`, phases only a run that decodes WAL enters ([ST-3](invariants.md#st-3--slot-cleanup-is-guaranteed-on-success-failure-and-crash)) | `invariant-violation` | Nothing on the row says which kind of run made it, so neither continues it; no retry against the server changes that, and an operator reads the row before anything is dropped. A row the other kind of run wrote is `resume-mode-mismatch`. |
| `resume-mode-mismatch` | The checkpoint row handed to a `Runner` was written by the other kind of run: the quiesced run was handed a row that names a slot and publication, a live run's; or the live run was handed a row that names neither, a run's that blocked writes and left the source fenced ([ST-3](invariants.md#st-3--slot-cleanup-is-guaranteed-on-success-failure-and-crash)) | `environmental` | The stopped run holds the table in its own mode: continuing a decoding row without its slot would leave the slot as nobody's and the changes it carried unapplied, and a quiesced row names no position a stream could start from. Nothing is written. Run the same statement again in the stopped run's mode to finish it — on the CLI, with `--block-writes SCHEMA.TABLE` added for a run that blocked writes, or without it for a live run — or abandon it with `pg-sprite discard SCHEMA.TABLE` (`Runner.Discard`). Until then a fenced source refuses every write with `55006`, and a live run's slot pins WAL. |
| `shadow-unrecorded` | A relation already bears the target's derived shadow name while no checkpoint row records a run for the target, so nothing says which statement the shadow embodies ([ST-2](invariants.md#st-2--an-incompatible-checkpoint-is-distinguishable-from-a-transient-read-error)) | `environmental` | A leftover from a run whose row was deleted, or a relation someone else named; `DropShadow` removes the engine's own leftover and the run starts over. The wrapped `ErrShadowExists` is reachable with `errors.Is`. A `Runner.DiscardGone` of a table dropped after its run stopped refuses such a relation too, wrapping nothing: with the table gone there is no owner to prove it the engine's, so an operator drops it by hand. |
| `resume-shadow-gone` | The checkpoint row handed to a `Runner` resume is one whose swap has not committed — `copying`, `catching_up`, `reconciling`, `verifying`, or a `cutover` whose swap rolled back — and records a shadow under which no relation stands ([ST-2](invariants.md#st-2--an-incompatible-checkpoint-is-distinguishable-from-a-transient-read-error)) | `environmental` | Something other than the engine dropped the shadow; the run can neither continue on it nor start over on its own while the row stands. The refusal writes nothing. Running the statement again with a restart (`--restart`, `RunOptions.Restart`) discards the row and what it holds and starts over; by hand: A quiesced row is left for the operator to `Store.Delete`, and the next run builds a fresh shadow; the source keeps its write fence until that run's swap or `DropWriteFence`. A live row also names a slot, which retains WAL while it stands and which the next run would meet when it creates its own: the operator drops it with `decode.DropSlot` and then deletes the row; a live source has no fence. The wrapped `ErrShadowNotFound` is reachable with `errors.Is`. |
| `resume-slot-foreign` | The slot wearing the row's derived name is not this route's — a physical slot, or a logical slot of another database — so neither a clean resume nor a reconcile may decode from it or replace it, whatever its WAL status says; or a `Runner.Discard` that found no row for its table met a slot of the table's derived name that a non-terminal row of another table names, since two tables can derive the same name ([ST-3](invariants.md#st-3--slot-cleanup-is-guaranteed-on-success-failure-and-crash)) | `environmental` | Something else took the engine's derived name after the row was written; an operator renames or drops that slot, and the resume is inspected again. From a discard the slot is the other table's run's and is left for it: when the other row already stands, the discard refuses before it drops anything; only a row saved between its reading and the slot's drop is met after the discard's own shadow and fence are gone. Once the other run ends, a discard called again drops the slot if it is still there. The refusal also answers `errors.Is` for `decode.ErrForeignDecodingState`. |
| `resume-publication-foreign` | A `Runner.Discard` or restart (`RunOptions.Restart`, and the abandon of a data fault) of a live run, or a discard of a standing table whose slot no row records, met the publication of the slot's name in a shape the slot's drop would refuse: it publishes no table or more than one, publishes through a row filter or a column list, or is not published for every operation of explicit tables alone. A publication that publishes no table under a live row whose recorded source relation no longer exists is the run's own, emptied by that table's drop, and is dropped with the slot instead; one emptied by hand while the source stands is refused ([ST-3](invariants.md#st-3--slot-cleanup-is-guaranteed-on-success-failure-and-crash)) | `environmental` | The slot's drop judges the publication only once the slot is gone, so a discard that went ahead would drop the shadow and the slot and then stop with the publication left, and meet the same publication on every later call. The discard refuses before it drops anything instead. The publication is read without the slot's lock, so one altered after the reading is still met at the drop, after the shadow and the slot are gone, and the next discard refuses it up front. An operator reads the publication, drops it (`DROP PUBLICATION`) or alters it back to the run's table, and discards again; the discard then drops the shadow, the slot, and the row. The refusal also answers `errors.Is` for `decode.ErrForeignDecodingState`, and wraps the `*decode.ForeignStateError` naming the publication and what is foreign about it. |
| `resume-slot-held` | The row's slot is intact and the server still serves it, but another backend holds it, so no stream can be opened on it now; the holder's PID is named ([ST-4](invariants.md#st-4--slot-loss-is-a-modeled-state-transition-not-a-crash)) | `environmental` | A walsender of this engine's earlier process that has not yet noticed its client is gone lets go within `wal_sender_timeout`, or, on a server where it is `0`, only once the connection is found dead, which can take hours; anything else streaming from the engine's slot is an operator's to end. The resume is inspected again once the slot is free; a row already in `reconciling` is not refused, since the reconcile's drop waits the holder out. From `Runner.Run` the error also carries a `*StandingRunError` (`errors.As`) naming the shadow, the slot and publication, and the row the stopped run leaves meanwhile. |
| `resume-slot-backlog` | The row's slot is intact and free, but it already holds more WAL its stream has not confirmed than the run's slot lag ceiling (`CatchupOptions.SlotLagCeiling`); the slot, its unconfirmed WAL, and the ceiling are named ([ST-3](invariants.md#st-3--slot-cleanup-is-guaranteed-on-success-failure-and-crash)) | `environmental` | The catch-up judges that measure against the same ceiling at the end of its first cycle, and a stream reopened that far behind is not expected to read through the backlog within one cycle, so the resume would stop `stream-behind` after its copy had cleared and begun refilling the shadow, adding WAL to the slot. The check reads the slot `InspectResume` already read, before the stream opens or the copy restarts, so no shadow row is cleared or copied and the slot confirms nothing; a `cutover` row whose swap rolled back has already been written back to `catching_up`, the phase the resume would write anyway. It judges the slot as it stands at the resume, not the first cycle: the cluster's writes during that cycle add to the measure, so a resume admitted just under the ceiling can still stop `stream-behind`. The refusal wraps a `*SlotBacklogError` carrying the slot, its `Unconfirmed` WAL, and the `Ceiling`, in bytes, and from `Runner.Run` a `*StandingRunError` naming the shadow, the slot and publication, and the row the stopped run leaves. Resume with a ceiling above the backlog and room on the volume for it (`--slot-lag-ceiling`; the resume's disk check already discounts the WAL the slot holds), or start over with a restart (`--restart`, `RunOptions.Restart`), which drops the slot, or abandon the run (`pg-sprite discard SCHEMA.TABLE`, `Runner.Discard`), which drops the slot and does not run the change. An unconfirmed measure the server cannot take, on a server in recovery, is not refused here; the catch-up's first reading fails closed on it. A reconcile's fresh slot is not checked, since it holds none. |
| `copy-shadow-mismatch` | The `Runner`'s re-mint of the copier cause of the same name ([ST-6](invariants.md#st-6--preflight-before-the-first-write)); the copier table below says what it means | `invariant-violation` | The copier table below. |
| `copy-frontier-broken` | The `Runner`'s re-mint of the copier cause of the same name ([CO-4](invariants.md#co-4--the-copyapply-ordering-invariants)), and the `Runner`'s own refusal of a copy that returned without error at a watermark short of the key space; the copier table below says what it means | `invariant-violation` | The copier table below. |
| `copy-chunks-in-flight` | The `Runner`'s re-mint of the copier cause of the same name ([LK-3](invariants.md#lk-3--pending-work-is-claimed-exactly-once-and-wait-means-finished)); the copier table below says what it means | `invariant-violation` | The copier table below. |
| `copy-chunk-unknown` | The `Runner`'s re-mint of the copier cause of the same name ([ST-6](invariants.md#st-6--preflight-before-the-first-write)); the copier table below says what it means | `invariant-violation` | The copier table below. |
| `copy-conversion-drift` | The `Runner`'s re-mint of the copier cause of the same name, of the drift the verifier's guarded reads refuse on during verification, and of the drift the flusher's guarded writes refuse on during catch-up and the cutover's drain — each wraps `chunksql.ErrConversionDrift`, so the same event reads as this cause whichever of them noticed it — and a resume whose row carries a shadow proof with a conversion fingerprint that differs from the one the shadow under its name re-derives in that fingerprint alone: the shadow is the one the build made, and the catalog its conversions resolve in has changed since ([CO-9](invariants.md#co-9--decision-reads-resolve-to-the-real-catalog)); the copier table below says what it means | `environmental` | The copier table below. From `Runner.Run` the error also carries a `*StandingRunError` (`errors.As`) naming the shadow, the write fence or the slot and publication, and the row the stopped run leaves until it resumes, once the change is undone, or is started over or abandoned. |

Not every error a shadow operation returns is a refusal. `BuildShadow` applies the gated
statement to the empty shadow, and a statement the server itself rejects there — an index
whose access method has no operator class for a retyped column (SQLSTATE `42804`), a
constraint the new type cannot satisfy — surfaces as the server's `*pgconn.PgError`, wrapped
with the shadow's name and reachable with `errors.As`; `RefusalCauseOf` returns the empty cause
for it. An importer routes those by SQLSTATE, as it does for any other statement it runs, and
need not expect a `RefusalCause` for a change the server would have rejected on the source too.
`InspectSwapped` answers two catalog states with sentinels rather than refusals, because each
names the resume's next step rather than a fault: `ErrNotSwapped` (the source still bears its
name; no swap committed, so the resume runs `Cutover`) and `ErrOldTableNotFound` (the shadow
bears the source's name and the retained source's OID is gone from the catalog; the drop already
committed, so the change is complete). Both are reached with `errors.Is`, and `RefusalCauseOf`
returns the empty cause for them.

The four `resume-row-*` causes are `invariant-violation` because they describe the caller's
dispatch, not the database: a row's phase says which operation reads it. An importer that
loads a row reads `Phase.Terminal()` first — `done` and `failed` rows are reported, never
resumed — then hands a `cutover` row to `InspectSwapped`, and only a row in any other phase
to `InspectResume`. A caller that dispatches in that order never sees `resume-row-terminal`
or `resume-row-cutover`; one that does has a dispatch bug to fix, not a retry to make. The
`Runner` does that dispatch itself, so from it only `resume-row-terminal`,
`resume-row-mismatch`, and `resume-row-decoding` can surface: a caller that hands it a
`done` row, a row written for another shadow, or a row that neither kind of run writes. A
row that the other kind of run made is `resume-mode-mismatch`, which is `environmental`:
it describes a stopped run standing on the server, not the caller's dispatch, and finishing
the run in its own mode or discarding it clears it.

The five `copy-*` causes are the shadow-cause face of the copier's refusals: the `Runner`
re-mints every `copier.RefusalCause` as a shadow cause (the table in the next section maps
them) so a caller of `Runner.Run` reads one vocabulary whether the refusal came from a shadow
operation or from the copy. The copier's lock, proof, and relation refusals map onto the
`shadow-lock-*`, `shadow-proof-empty`, and `cutover-relation-replaced` rows above; the five
`copy-*` rows name the ledger, frontier, and conversion-resolution faults that have no
shadow-operation counterpart, and are described once, in the copier table. The same literal in both vocabularies means the
same fault, so a log line that carries only the string is unambiguous.

Only the copier, the shadow operations, and the `Runner` carry typed causes today. The
applier's and the checksum pass's refusals — the same lock, proof, shadow, and relation
checks, made before a catch-up or a verification pass writes or reads — are fail-closed
under `ErrInvariantViolation` with the invariant tagged in the prose (`(LK-1)`, `(ST-6)`)
and no cause, so `RefusalCauseOf` returns the empty cause for them; an importer routes those
on the sentinel alone.

### Copier refusals, keyed on `copier.RefusalCause`

The closed set is `copier.RefusalCauses()`, carried by the `*copier.RefusalError` that
`NewCopier`, `Copier.Run`, and the chunker return; `copier.RefusalCauseOf` reads it through
wrapping. Every one of these refusals is fail-closed under `copier.ErrInvariantViolation`, the
same sentinel the shadow operations use. The `Runner` re-mints each as the shadow cause in the
last column, wrapping the copier's refusal so both `RefusalCauseOf` readers answer and
`errors.Is` still reaches whatever the copier wrapped — the lock session's loss, the server's
error. A refusal from `Runner.Run` therefore carries both causes; an importer that calls the
copier directly reads the copier's. A lock or relation fault during the copy phase surfaces
from `Runner.Run` under the shadow-operation name — `shadow-lock-lost`,
`cutover-relation-replaced` — by design: the fault is the same one a shadow operation would
refuse on, and the reaction is the same, whichever phase noticed it first.
`copier.RefusalCause.Class()` answers the `class` column below as a `refusal.Class`, and every
re-mint keeps the copier cause's class, so an importer reading either vocabulary routes the
same way.

| `copier.RefusalCause` | What the refusal says | `class` | Why | Re-minted by `Runner` as |
| --- | --- | --- | --- | --- |
| `copy-proof-empty` | The copy-and-swap target proof is the zero value ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `invariant-violation` | Only the preflight checks mint a populated proof; a zero one was constructed, not earned. | `shadow-proof-empty` |
| `copy-shadow-mismatch` | The shadow handed to the copier does not describe a copy into the proven target's shadow: it is nil or empty, built for another table, the source itself by name or by OID, missing the relation OIDs the per-chunk check compares against, or its copy columns do not carry the primary key ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `invariant-violation` | The caller paired a target with a shadow built for something else; no retry against the server changes that. | `copy-shadow-mismatch` |
| `copy-lock-unproven` | The copier was handed no table lock session, or one whose proof is empty or names a different table ([LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table)) | `invariant-violation` | A caller passed a lock that cannot cover this table; refused before any connection opens. | `shadow-lock-unproven` |
| `copy-lock-lost` | The table lock session reported that it lost the lock, before the copy began or while a chunk was in flight ([LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table)) | `environmental` | The interrupted chunk's transaction is rolled back and the landed watermark stands; re-acquire the lock and resume from it. The refusal also answers `errors.Is` for `dbconn.ErrTableLockLost`. | `shadow-lock-lost` |
| `copy-lock-held-elsewhere` | `pg_locks`, read from the connection about to write a chunk, shows the table lock granted to a backend other than the lock session's own ([LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table)) | `environmental` | Another engine instance holds the table; this copy yields and the operator decides which run continues. This cause comes back as a `refused` verdict with a nil error; when the verifier or the checkpoint store notices the loss first, the same stop is instead a `failed` verdict coded `invariant-violation`. Either way automation does not retry it, whatever the class says; once the operator has ended the other holder or let it finish, running the same statement again resumes from the checkpoint row, and a rerun while the holder lives is refused `table-lock-held` naming its backend. A session only waiting on the key in `pg_locks` (`granted = false`) is not a holder and does not cause this refusal. | `shadow-lock-held-elsewhere` |
| `copy-lock-unconfirmed` | `pg_locks`, read from the connection about to write a chunk, shows no session holding the table lock, although the lock session has not reported loss ([LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table)) | `environmental` | The lock is gone from the server's point of view before the session noticed; re-acquire and resume. On a run's first chunk, with the lock session still healthy, it is a wiring error instead — the lock session and the pool reach different databases — and re-acquiring refuses the same way; escalate it. The refusal also answers `errors.Is` for `dbconn.ErrTableLockNotHeld`. | `shadow-lock-unconfirmed` |
| `copy-relation-replaced` | The source or the shadow is no longer the relation its proof was minted for: the name no longer resolves, resolves to another OID, or the key column the proof says is a primary key answered a boundary query with `NULL` ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `environmental` | The proof describes a table that no longer exists; drop the shadow and start the change over from preflight. | `cutover-relation-replaced` |
| `copy-frontier-broken` | The copier's own accounting of the key space broke: a chunk was cut with its lower bound above its upper, a claimed chunk does not start at the cut frontier, or the copy returned without error at a watermark short of the key space ([CO-4](invariants.md#co-4--the-copyapply-ordering-invariants)) | `invariant-violation` | The chunker produced a sequence it cannot have produced; report it, since the watermark it would have saved cannot be trusted. | `copy-frontier-broken` |
| `copy-chunks-in-flight` | The copy's ledger and its workers disagree about what landed: a worker landed a chunk the ledger had not in flight, or the copy stopped without error with chunks still in flight ([LK-3](invariants.md#lk-3--pending-work-is-claimed-exactly-once-and-wait-means-finished)) | `invariant-violation` | The ledger is the only record of what the watermark covers; a disagreement means the watermark cannot be trusted either way. | `copy-chunks-in-flight` |
| `copy-chunk-unknown` | A chunk no chunker cut — a zero `Chunk`, or one built with `NewChunk` — was fed back to the chunker as if it had been copied ([ST-6](invariants.md#st-6--preflight-before-the-first-write)) | `invariant-violation` | The caller marked work the chunker never handed out; the chunker's frontier is the only authority on what was cut. | `copy-chunk-unknown` |
| `copy-conversion-drift` | The functions, operators, types, or collations under a name the shadow's `USING` conversion expressions spell, in `pg_catalog`, the source schema, or `public`, are no longer the ones the shadow build digested into the proof's conversion fingerprint: one was created, replaced, or dropped since the build ([CO-9](invariants.md#co-9--decision-reads-resolve-to-the-real-catalog)) | `environmental` | Something other than the engine changed the catalog the expressions resolve in, so a chunk copied now could run a different conversion than the build did; the refusal lands before that chunk is written, or, for a change that commits between the chunk's check and its write, under `READ COMMITTED` by a second check after the write that rolls the chunk back before it commits. An operator who meant the change starts the run over, which builds a shadow against the new catalog; one who did not undoes it, and the resume compares the same fingerprint again. A shadow that converts columns without a fingerprint, or carries one while converting none, is refused as `copy-shadow-mismatch` before any connection opens. | `copy-conversion-drift` |

Not every error the copier returns is a refusal. A chunk `INSERT` the shadow itself rejects —
a `CHECK` the gated statement added that the source's rows violate (SQLSTATE `23514`), a value
the retyped column cannot hold (class `22`) — surfaces as the server's `*pgconn.PgError`,
wrapped with the chunk's bounds and reachable with `errors.As`; `RefusalCauseOf` returns the
empty cause for it, and the `Runner` passes it through unchanged. That is the copy-time face of
the same rule `BuildShadow` follows above: a change the server rejects against the data is the
server's answer, routed by SQLSTATE, not a fault in the engine's state.

### `unsupported-statement` on the create path, keyed on `CreateShapeCause`

The closed set is `executor.CreateShapeCauses()`. The cause travels with the plan statement
and reaches the verdict through `planRefusal`. In process, `executor.CreateShapeCauseOf` reads
the cause from an error and `CreateShapeCause.Class()` answers the `class` column below as a
`refusal.Class`. A plan decoded from JSON already carries the producer's class in
`Statement.Class`, which is authoritative there: `Statement.Cause.Class()` answers `""` for a
cause added in a newer engine than the importer's pinned library.

| `CreateShapeCause` | What the refusal says | `class` | Why |
| --- | --- | --- | --- |
| `partition-of` | Attaching a partition locks the partitioned parent, which the absence proof does not cover | `capability-boundary` | A proof the engine could mint but does not yet. |
| `inherits` | Binding to an existing parent is outside the absence proof | `capability-boundary` | As above. |
| `like` | Reading an existing source table is outside the absence proof | `capability-boundary` | As above. |
| `of-type` | Binding to an existing composite type is outside the absence proof | `capability-boundary` | As above. |
| `unsupported-kind` | The statement kind is outside the plain `CREATE TABLE` and `CREATE INDEX` shapes the create path runs | `capability-boundary` | A route that may be modeled later. |
| `published-without-key` | A permanent table declares no primary key while a publication `FOR ALL TABLES`, or `FOR TABLES IN SCHEMA` its schema, publishes updates or deletes; under the default replica identity PostgreSQL rejects every `UPDATE` and `DELETE` on it once it exists | `by-design` | The statement has to change: the detail names the publications and the fix, a primary key in the `CREATE TABLE`. |
| `if-not-exists` | A name-only no-op cannot prove the existing relation has the requested shape or is valid | `by-design` | A permanent decision with a deliberate path: declare the shape and let `diff` converge it. |
| `duplicate-name` | A desired set claims the same relation name twice | `by-design` | A permanent decision about input coherence; the fix is in the desired set. |
| `concurrently` | A table born this run has no traffic to protect, and a plain build cannot leave an invalid index behind a failure | `by-design` | A permanent, reasoned decision that names the better idiom: the plain build. |
| `multiple-operations` | The statement and operation parse boundaries disagree about the statement's operation count | `invariant-violation` | A defensive check against a state the build should not produce; nothing is missing and no environment is at fault. |

## Keep reason and class orthogonal

`class` is a separate field, not a prefix or suffix on `reason`. Existing
`outcome`/`reason`/`detail`/`safer_idiom` fields and the exit-code contract are unchanged.
The addition preserves the useful specificity and stability of existing reason tokens while
giving consumers one closed routing vocabulary.

Encoding the class into `reason` lost because it would rename every existing token, multiply
otherwise identical reasons, and make consumers parse a compound convention. Assigning a new
exit code to each class lost because exit code 2 has one valuable process-level meaning:
refused, nothing committed. Shell status is too small a surface for the reason, class, and owner
axes, and changing it would break the existing gate.

For example, an `UPDATE` backfill changes only by additive fields:

```json
{
  "outcome": "refused",
  "reason": "unsupported-statement",
  "statement": "UPDATE accounts SET normalized_name = lower(name)",
  "detail": "only ALTER TABLE, CREATE INDEX, ALTER INDEX ... RENAME TO, and ALTER TYPE ... ADD VALUE statements are supported by the imperative front door"
}
```

```json
{
  "outcome": "refused",
  "reason": "unsupported-statement",
  "class": "no-online-safety-problem",
  "owner": "data-change-runner",
  "statement": "UPDATE accounts SET normalized_name = lower(name)",
  "detail": "only ALTER TABLE, CREATE INDEX, ALTER INDEX ... RENAME TO, and ALTER TYPE ... ADD VALUE statements are supported by the imperative front door"
}
```

## Name the owner, do not hide it in prose

`no-online-safety-problem` refusals also carry an optional structured `owner` field. Its
closed values are:

| Owner | Work it names |
| --- | --- |
| `data-change-runner` | Data changes and backfills owned by the application's data change runner (the tool that runs its versioned SQL or ORM changes). |
| `declarative-front-door` | Catalog bootstrap and convergence from a desired `CREATE TABLE`; `CREATE TABLE` keeps its pointer to `diff`. |
| `direct-operator` | Nobody else's tool: the statement has no online-safety problem, so whoever operates the table runs it directly, through whatever review the object warrants. This is the matrix's ⚪ half of T3; the three owners above are its 🔵 half. |
| `provisioning` | Access control and replication provisioning — grants, roles, row-level-security policies, publications, subscriptions — owned by infrastructure-as-code. |

Prose in `detail` remains: it explains the concrete command or constraint to a human. Prose
alone lost because machine routing is the purpose of this contract; parsing a sentence would
recreate the problem that `class` solves. `owner` is absent outside
`no-online-safety-problem` and required for every refusal in that class. `direct-operator` is
a named value rather than an absent one so that the ⚪ and 🔵 halves stay legible apart in
the JSON: a consumer that hands 🔵 refusals to another tool must not hand ⚪ refusals to
nobody.

## Make an unclassified refusal unrepresentable

The implementation follows the repository's proof-type idiom: unexported fields and a
validating constructor make a valid refusal the only value downstream renderers can receive.
Refusal constructors take a non-zero class (and require a valid owner exactly for
`no-online-safety-problem`) rather than constructing a `Verdict` and filling fields later.
`pkg/verdict` implements it as the `Refusal` proof type: `NewRefusal(class, reason, owner)`
rejects the zero or an unknown class, an unknown reason, and an owner outside
`no-online-safety-problem`; the per-class constructors (`CapabilityBoundary`,
`NoOnlineSafetyProblem`, `ByDesign`, `Environmental`, `InvariantViolation`) are total for
valid inputs; and `Verdict.WithRefusal` is the only way a verdict acquires its
`outcome: refused`, `reason`, `class`, and `owner` together.

A registry names every refusal key — a typed cause where one exists, a site where none does —
together with its reason, class, and optional owner. A completeness test derives the keys
from production (`verdict.Reasons()`, `executor.CreateShapeCauses()`,
`preflight.PartitionRefusalCauses()`, the admission sentinel sets, and a walk of the remaining
refusal sites) and fails if a key is absent, carries the zero class, or violates the owner
rule. The registry has two halves: `pkg/plan/refusal.go` classifies the keys that travel with
a planned statement (`CreateShapeRefusal`, `PartitionRefusal`, `RouteRefusal`,
`DestructiveChangeRefusal`, `RowSecurityReviewRefusal`, `RowSecurityMissingTableRefusal`), and
`pkg/migrate/refusal_registry.go` classifies statement kinds at the gate, the admission
sentinel sets, and the imperative sites; `TestRefusalRegistryIsComplete` in `pkg/migrate`
covers both halves. Keying on causes is what gives the test correspondence rather than presence: a registry
keyed on sites alone would go green with `admissionRefusalVerdict` classified
`capability-boundary` while it minted a `by-design` refusal for every `CREATE ... IF NOT
EXISTS`.

RLS preview uses the plan registry's `capability-boundary` refusal for review-only
policy deltas. A missing target is created with its row security, so preview
and apply refuse it only when the existing-table executor finds the table gone
under its lock; that case uses the shared `RowSecurityMissingTableRefusal`, with
class `environmental`. Atomic RLS execution uses `migrate.RowSecurityRefusal`:
missing owner or database CREATE privileges (including PostgreSQL SQLSTATE 42501),
missing schema CREATE for a new table, and an unknown create owner carry
`insufficient-privileges` / `environmental`; an absent target table carries
`unsupported-statement` / `environmental`; a name the new table claims that the
catalog already holds carries `create-collision` / `environmental`; a new
table's shape refusals use the create path's admission classes; unsupported
declarations or target shapes carry `unsupported-statement` / `capability-boundary`. Operational failures
remain failures. Typed privilege causes take precedence over the executor's general
admission sentinel. The registry tests cover these mappings and refusal classes.

The test also pins a sentinel set of keys it must find — at least one cause from each closed
set and the `KindOther` catch-all — so that a change to how refusal verdicts are constructed
cannot make the deriver find zero sites and pass vacuously on an empty set. This is the same
house pattern as the proof types in
[the TCB model](tcb-model.md#make-illegal-states-unrepresentable) and the derived proof-type
registry completeness harness in `internal/safety`, whose `sentinelProofTypes` exists for the
same reason: do not maintain a test-only shadow list that can drift from production, and do
not let the derivation's own failure look like success.

The map in this document is pinned: the `docs_test.go` guards
in `pkg/verdict`, `pkg/executor`, `pkg/preflight`, `pkg/schemachange`, and `pkg/copier` fail
when a `Reason`, `CreateShapeCause`, `PartitionRefusalCause`, `CopySwapRefusalCause`, or either
package's `RefusalCause` exists in the code without a row here, so a new discriminator value
cannot land unclassified. The shadow, copier, preflight, and create-path guards go one step
further and compare each cause's `Class()` to its row's `class` cell, so the two cannot
disagree, and each asserts that every class a cause answers is a member of
`refusal.Classes()` — every typed refusal cause the core mints (`copier.RefusalCause`,
`schemachange.RefusalCause`, `preflight.PartitionRefusalCause`,
`preflight.CopySwapRefusalCause`, `executor.CreateShapeCause`) answers a `Class()` held this
way, and the guards read the cause tables through one shared reader
(`internal/testutil`), so each table is located and parsed the same way in every package;
`pkg/refusal`'s guards hold its classes to the vocabulary table above and every `class`
cell of every cause table in this document to its closed set, so a cause table cannot
classify a cause under a class the engine cannot name; `pkg/verdict`'s holds every one of
them to be a `verdict.Class`, the verdict adding only `no-online-safety-problem`; and
`pkg/plan`'s holds the registry's class for each create-shape and partition cause to that
cause's own `Class()`, so the registry's explicit classification and the cause's cannot
drift apart.

## Shared vocabulary with the capabilities matrix

The [capabilities matrix](capabilities.md) tiers every operation and marks each row, and the
[capabilities contract](capabilities-contract.md) defines its machine-readable form. Tier
and mark map to refusal class as follows; the contract's
[shared refusal vocabulary](capabilities-contract.md#shared-refusal-vocabulary) reuses these
words rather than defining its own:

| Matrix tier or mark | Refusal class |
| --- | --- |
| T2 — planned | `capability-boundary` |
| T3 ⚪ — no online-safety problem (`owner: direct-operator`), or T3 🔵 — another tool class owns it (any other owner) | `no-online-safety-problem` |
| T3 ❌ — no online mechanism / deliberately refused form | `by-design` |
| T1 — supported today | No capability refusal; a run may still be `environmental` |
| — | `invariant-violation` has no tier: it reports a defect in pg-sprite, not a property of the operation |

The ❌ rows for index maintenance (`drop-index`, `reindex`) span two classes: the plain form
refuses as `by-design`, while the concurrent form, which is the direct statement the operator
runs, refuses as `no-online-safety-problem` with `owner: direct-operator`. Both carry the
row's `index-statement` reason.

The matrix, its contract, and this document define one vocabulary and must change together.
The matrix describes the operation independent of a run; the verdict reports how one run met
that contract. Where the two disagree, the cause tables above are the decision.

## Compatibility and rollout

This is an additive JSON change. Consumers that ignore unknown fields are unaffected;
consumers that understand `class` stop maintaining their own reason buckets. Text renderers
show the class and, when present, owner. Exit code 2 retains its meaning, and every existing
reason string remains byte-for-byte unchanged. `demo/tour.sh` asserts the class on the JSON
surface alongside the reason and cause.

The work landed in three steps:

1. This contract, with the docs guards that pin its cause tables to the code. *(done)*
2. Engine classification, CLI surfaces, and the documentation sweep as one change. The
   capability-statement sync rule moved `capabilities.md`, `limitations.md`, the root README,
   and demo assertions together: `limitations.md` no longer claims every refusal means an
   online-safety guarantee cannot be provided, the root README says some refusals mean there
   is no online-safety problem here, and the matrix mark for the `NOT VALID` foreign key on a
   partitioned parent was corrected. This step added
   [RF-7](invariants.md#refusals-and-preflight-rf) — every refusal carries a non-zero class,
   and `owner` is present exactly for `no-online-safety-problem` — because the registry
   describes shipped behavior, and the constructor and completeness test enforce it. RF-5 and
   RF-6 are unchanged and are cited above because the map must agree with them. *(done)*
3. Make the replay corpus assert the engine-emitted class — and, where RF-7 requires one, the
   owner — instead of curating its own classification. Only the three operation-scoped
   classes are pinnable; `environmental` and `invariant-violation` describe the run and are a
   mismatch by definition. *(done)*

Non-goals are changing exit codes, changing any existing reason string, implementing a missing
backend, or changing the capability tier of an operation (the one matrix-mark correction above
is a fix to a mark that already disagrees with `limitations.md`, not a re-tiering).
