# Atomic row security changes

The dedicated executor, available through the Go API and `migrate --desired`, converges the complete RLS definition of one existing
ordinary table. It does not change columns, indexes, or constraints. When the
table does not exist yet, `migrate --desired` [creates it with its row security](#create-a-missing-table-with-its-row-security)
in one transaction instead. `diff` remains a preview. See the [CLI workflow](declarative-row-security.md#apply-the-declaration) for commands and output.

## Call the Go API

Use `statement.ParseDesiredWithRowSecurity` on the same SQL you preview with
`diff`, then call the dedicated executor with an existing `dbconn` pool:

```go
desired, err := statement.ParseDesiredWithRowSecurity(`
    CREATE TABLE documents (
        id bigint PRIMARY KEY,
        owner_id bigint NOT NULL
    );
    ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
    CREATE POLICY readers ON documents FOR SELECT USING (owner_id = 7);
`)
if err != nil {
    return err
}
report, err := executor.ExecuteRowSecurity(ctx, pool, "public", desired, executor.Budget{
    LockTimeout:      100 * time.Millisecond,
    StatementTimeout: 5 * time.Second,
})
if err != nil {
    return err
}
// report.Statements contains the committed statements; an empty slice means no change.
```

The executors read no copy-and-swap checkpoint row. A host whose tables a
copy-and-swap run may also change calls `migrate.RunRowSecurity` instead
(`migrate.RunReviewedRowSecurity` for a reviewed sequence, and
`migrate.RunReviewedCreateWithRowSecurity` for a reviewed create of an absent
table), as `migrate --desired` does: it takes the table's lock that a
copy-and-swap run holds, never waiting for it, refuses the change over a
stopped run, and then runs the same executor
([stopped runs](schemabot-integration.md#a-stopped-run-holds-its-table)).

`StatementTimeout` also caps the entire attempt. There is no approval token or
saved fingerprint. Orchestrators retain their own replan and consent rules.
Changing an RLS definition can widen access even when no data is deleted.

## Execution contract

1. Validate the parsed declaration and nonzero budgets.
2. Begin one transaction with a deadline for the entire attempt and transaction-local
   lock and statement timeouts. Materialize the desired SQL in a rolled-back savepoint
   on the same connection before blocking the target.
3. Acquire `ACCESS EXCLUSIVE`, recheck privileges, and read the live definition.
   Refuse unsupported table shapes or any table delta.
4. If RLS already matches, finish without policy DDL. Otherwise change only what differs:
   drop each live policy the file removes or defines differently, apply ENABLE/DISABLE or
   FORCE/NO FORCE only where the setting changes, then create each new or changed policy
   with its comment, and last set the comment of each policy whose comment alone changes.
   A policy is replaced when its name, command, permissive or restrictive mode, roles,
   `USING`, or `WITH CHECK` differ. When only its comment differs, the run issues
   `COMMENT ON POLICY ... IS '...'`, or `IS NULL` when the file drops the comment, and the
   policy keeps its catalog row, as does a policy the file keeps as it is. A renamed
   policy is a drop and a create, and every drop runs before any create because a policy
   name is unique per table. Comment statements come after every statement that changes
   access; they name a policy that exists before and after, so they conflict with none.
   Live SQL is rendered from the inspected desired catalog, not replayed from the input.
5. Read back the complete definition. Commit only if it matches the desired model.

The lock blocks reads and writes briefly; this is bounded metadata DDL, not an
online copy. Other sessions never see the intermediate policy set. A failure before
commit rolls back every change. A lost commit response is an unknown outcome:
inspect the database before retrying. This is conservative: any commit error is
reported as unknown, even if cancellation may have prevented COMMIT from being sent.
There are no automatic retries.

Expiration of PostgreSQL’s lock timer reports `budget-lock-exceeded`. The statement
or whole-attempt deadline reports `budget-statement-exceeded`, including when the
whole-attempt deadline expires during a lock wait. The first limit reached wins. A missing target reports
`table-not-found`. Invalid declarations, unsupported targets, and insufficient
privileges report permanent `row-security-refused` outcomes, preserving the underlying
cause. A reviewed SQL mismatch reports permanent `row-security-plan-changed`: no target
RLS statements ran; preview again and review the new SQL before retrying. This is separate
from declaration and privilege refusals, which include unresolved policy roles and qualified helper functions during
scratch inspection, and policies that read a table whose policies read the target
back, checked under the target lock (see
[declarative row security](declarative-row-security.md)). Caller cancellation is kept separate from budget exhaustion.

The caller needs table-owner privileges and permission to create the temporary
scratch schema. Both privileges are checked before locking and checked again under
the lock. Roles and qualified helpers must already exist. Grants, role
membership, helper bodies, authentication, and Supabase-managed schemas are outside
this operation. Application authorization tests are still needed. Concurrent
administration of those dependencies is not serialized by the table lock.

## Invariants and tests

- **RS-1:** Read the live baseline only after taking the target lock; never accept a
  caller-supplied diff as execution authority. Verify ownership before and after locking.
  Refuse table changes, including mixed changes, and unsupported table shapes before
  live DDL. A table change whose row security matches runs through
  `migrate.RunDesiredWithRowSecurity` instead, which never writes row security.
- **RS-2:** All policy/settings changes and the final catalog comparison share one
  transaction. Fault injection after live DDL must prove the original state survives.
- **RS-3:** Bound lock waits, individual statements, and the entire attempt. Cancellation
  or lock exhaustion must leave the original policies intact.
- **RS-4:** Execute only admitted RLS statements against the qualified target, with a
  pg_catalog-only search path. Scratch objects never persist. Verify convergence before commit.

These checks belong to the executor, regardless of whether a CLI or orchestrator
calls it. SchemaBot can retain its existing replan and consent workflow.

## Create a missing table with its row security

When the desired table does not exist, `executor.ExecuteDesiredRowSecurity`
creates it and its row security in one transaction, so no other session can see
the table before its policies. That matters wherever new tables are granted to
client roles by default: Supabase's default privileges grant every new table in
`public` to `anon` and `authenticated`, and a table created before its RLS is
readable and writable through the Data API until the RLS lands.

```go
budget := executor.Budget{LockTimeout: 100 * time.Millisecond, StatementTimeout: 5 * time.Second}
report, err := executor.ExecuteDesiredRowSecurity(ctx, pool, "public", "", desired, budget)
if err != nil {
    return err
}
// report.TableCreated is true when this run created the table; report.Statements
// begins with its CREATE TABLE.
```

`ExecuteDesiredRowSecurity` converges an existing table as `ExecuteRowSecurity`
does. For an absent table it proves the name is free and that the role can
create there, as the create owner when the fourth argument names one, then runs
the create. Callers that mint those proofs themselves can call
`ExecuteCreateWithRowSecurity` directly. One deadline covers the whole attempt,
the probes included. The create:

1. Probes the names the table and its indexes claim, then begins one transaction
   with the same budgets as the existing-table path. It checks database CREATE
   for the scratch schema and materializes the desired SQL in a rolled-back
   savepoint. A table shape the row security path does not support refuses
   here, before any target DDL.
2. Runs the admitted `CREATE TABLE` and its `CREATE INDEX` statements, qualified,
   as the create owner when one is set.
3. Reads back the names the table claimed. A name an occupant took after the
   probe, which makes PostgreSQL choose another, refuses as `create-collision`.
4. Renders and runs the RLS statements as for an existing table (RS-4).
5. Reads the owner after every statement has run, so an owner changed by an
   event trigger is caught; an owner other than the proven one is an invariant
   violation. Then it reads back the whole table, RLS included, and compares it
   with the desired file.
6. Commits. A lost commit response is an unknown outcome, as for an existing
   table.

A failure at any step before the commit leaves nothing behind.
`executor.PreviewDesiredCreateWithRowSecurity` runs the same transaction and
rolls it back, so `diff` and `migrate --dry-run` list exactly the statements a
run would commit. Because the preview runs the target DDL, no catalog change
survives it, but what a rollback does not undo does: an event trigger on that
DDL runs, and a sequence it advances keeps the value it reached. `diff --sql`
wraps the statements in `BEGIN` and `COMMIT`, with the `SET LOCAL search_path`
each part runs under: the table's statements under the schema and then
`public`, and the row security under `pg_catalog` alone. A table that appears
between planning and the preview is previewed as the existing table it now
is. A run does not execute a saved preview: it re-derives the statements. To
bind the run to a reviewed preview, use `ExecuteReviewedCreateWithRowSecurity`,
described under [Bind execution to reviewed SQL](#bind-execution-to-reviewed-sql).

A standalone type at the table's name refuses as `create-collision`. So does a
table that appears at the name between the probe and the `CREATE TABLE`: the
run rolls back, and the next run finds the table and converges it with
`ExecuteRowSecurity`.

- **RS-6:** A table created with row security commits together with its RLS or
  not at all. A failure at any step, including the readback, leaves no table,
  index, or policy behind.

## Bind execution to reviewed SQL

`PreviewRowSecurity` derives an ordered `RowSecurityPlan` using the same locked
admission and rendering as execution, then rolls back without target DDL. Preview
also takes a bounded exclusive table lock; it is not a lock-free catalog query.
Pass its `Statements` to `ExecuteReviewedRowSecurity` alongside the desired
schema. The executor regenerates the sequence under its own lock and compares
it exactly, including order and duplicates, before changing any target policy.
For example, after parsing `desired` as above:

```go
budget := executor.Budget{LockTimeout: 100 * time.Millisecond, StatementTimeout: 5 * time.Second}
plan, err := executor.PreviewRowSecurity(ctx, pool, "public", desired, budget)
if err != nil {
    return err
}
// Present plan.Statements for review, then pass the reviewed sequence unchanged.
report, err := executor.ExecuteReviewedRowSecurity(ctx, pool, "public", desired, plan.Statements, budget)
if err != nil {
    return err
}
// report.Statements is exactly the reviewed sequence, committed atomically.
```

A mismatch returns `ErrRowSecurityPlanChanged` and a zero report. An empty
reviewed sequence authorizes only a no-op; it never disables this check.

A table that does not exist yet binds the same way. Pass the `Statements` of
`PreviewDesiredCreateWithRowSecurity` to `ExecuteReviewedCreateWithRowSecurity`:

```go
plan, err := executor.PreviewDesiredCreateWithRowSecurity(ctx, pool, "public", "", desired, budget)
if err != nil {
    return err
}
report, err := executor.ExecuteReviewedCreateWithRowSecurity(ctx, pool, "public", "", desired, plan.Statements, budget)
```

It renders the whole sequence, the table and index statements and then the row
security, and compares it with the reviewed one before any target DDL. A
mismatch returns `ErrRowSecurityPlanChanged`. So does a table that is at the
name when the run starts: the reviewed create no longer describes the change,
and the run does not converge that table in its place. The table does not
exist yet, so the comparison holds no lock on it. A table created at the name
after the comparison makes the `CREATE TABLE` fail, and the run refuses as a
`create-collision`, leaving that table untouched.

A host whose tables a copy-and-swap run may also change passes the same
reviewed sequence to `migrate.RunReviewedCreateWithRowSecurity` instead. It
takes the advisory table lock a copy-and-swap run holds, keyed on the table's
name so it is taken before the table exists, never waiting for it, and reads
the checkpoint row under it. A row that a stopped run left for the name, such
as one whose table was dropped outside pg-sprite, refuses the create with
cause `copy-and-swap-run-stopped`; the run's shadow or slot may still stand.
The table is owned by `Options.CreateOwner`, which must be the owner the
preview used.

pg-sprite cannot yet finish or discard a stopped run whose table was dropped:
the run, `pg-sprite discard`, and `Runner.Discard` all resolve the table
first, and the refusal's advice to run the statement again does not apply.
Clear the run by hand, with no pg-sprite run on the table in progress:

1. Read the row: `SELECT shadow_table, slot_name, publication_name FROM
   pgsprite.pgsprite_checkpoint WHERE schema_name = 'public' AND table_name =
   'orders'`.
2. Drop the shadow, if it still stands, in the table's schema:
   `DROP TABLE public.<shadow_table>`.
3. Delete the row: `DELETE FROM pgsprite.pgsprite_checkpoint WHERE
   schema_name = 'public' AND table_name = 'orders'`.
4. For a row that named a slot, run `pg-sprite reap`, which drops the slot
   and its publication now that no row names them.

The reviewed create then runs.

Two more things a host branches on. A table at the name when the run starts
refuses with `ErrRowSecurityPlanChanged`, as a stale review does, and the
error also matches `preflight.ErrRelationExists`; on that one, preview and
run the change against the existing table through
`migrate.RunReviewedRowSecurity` instead of previewing the create again. And
an empty reviewed sequence is never valid here: the create always runs a
`CREATE TABLE`, so there is no no-op for it to authorize.

The owner is not part of the compared SQL. Pass the same `createOwner` to the
preview and the run: the table's owner bypasses its policies unless they are
forced, so a different owner changes who the reviewed policies exempt.

This binds the SQL to review, not every detail of the earlier database state.
For example, editing the predicate of a policy the reviewed plan already replaces
leaves the SQL unchanged, because the plan drops and recreates that policy either
way. Editing a policy the reviewed plan left alone changes the SQL, since the plan
now replaces it too, or comments on it when only its comment was edited, and the
run refuses. Changes to roles,
helper functions, grants, and authentication remain outside the table lock.
Orchestrators still own replan, consent, and application authorization tests.
There are no new CLI flags, approval tokens, or fingerprints.

- **RS-5:** Reviewed execution compares the full ordered generated SQL sequence
  under the target lock, before target DDL, and refuses any mismatch.

For persisted SQL scripts, `statement.ParseRowSecurityChange` validates that every
statement belongs to one qualified table's RLS operation. `Statements()` retains
the original ordered SQL for reviewed execution; `CanonicalSQL()` normalizes
formatting for comparison without reordering or dropping duplicates. This syntax
proof does not authorize execution or replace the executor's live checks.
