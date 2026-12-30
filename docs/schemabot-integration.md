# Future SchemaBot integration

pg-sprite is **orchestrator-neutral**: the engine is a standalone CLI, and a future orchestrator
will drive it through a thin SchemaBot-side adapter — nothing in the core engine changes for it.
No integration code lives in this repository today. The reference
orchestrator is [SchemaBot](https://github.com/block/schemabot), which already drives
[Spirit](https://github.com/block/spirit) for MySQL through a pluggable engine
abstraction; `pg-sprite` will ship as a new engine behind that same interface. This doc is the
**single home** for that integration — everywhere else the doc set says "the orchestrator" and
points here.

## Table of contents

- [Overview](#overview)
- [Verb mapping (conceptual)](#verb-mapping-conceptual)
- [The proposed SchemaBot-side contract](#the-proposed-schemabot-side-contract)
- [Outcomes of a checksum pass under the stream](#outcomes-of-a-checksum-pass-under-the-stream)
- [Invalid-index outcomes of a concurrent index build](#invalid-index-outcomes-of-a-concurrent-index-build)
- [Execution-mode verdicts and direct execution](#execution-mode-verdicts-and-direct-execution)
- [Stopping, resuming, and starting over](#stopping-resuming-and-starting-over)
- [The engine's own tables in a host's table listing](#the-engines-own-tables-in-a-hosts-table-listing)
- [The engine's own CHECK constraints an online attach adds](#the-engines-own-check-constraints-an-online-attach-adds)
- [Design constraints the integration imposes](#design-constraints-the-integration-imposes)

## Overview

The end goal is for SchemaBot to drive `pg-sprite` for PostgreSQL exactly the way it
drives Spirit for MySQL today — same PR workflow, same operator verbs, same status
surfacing:

- SchemaBot's **migration-engine interface** is the plug-in boundary: plan, apply, progress,
  and the control verbs (stop / start / cutover / cancel / revert / volume). Spirit
  (`type: mysql`) and PlanetScale (`type: vitess`) are existing implementations; a future
  adapter will register `pg-sprite` as a third (e.g. `type: postgres`).
- The **orchestration layer** is engine-neutral. It hands each change to the engine, polls
  progress, and turns control requests (`stop` / `start` / `cutover`, volume 1–11) into
  durable, owner-processed operations. Engines are selected by database `type`.

```diagram
   PR comment / CLI / API
            │
   ╭────────▼─────────╮     ╭─────────────────────────────────╮
   │  orchestration   │     │ migration-engine impls          │
   │  layer           │────▶│  • spirit      (type: mysql)    │
   │  plans, applies, │     │  • planetscale (type: vitess)   │
   │  control reqs    │     │  • pg-sprite   (type: postgres) │ ◀── this engine
   ╰──────────────────╯     ╰────────────────┬────────────────╯
                                             ▼
                                       PostgreSQL
```

pg-sprite's `go.mod` has two Go versions. The `go` line, `1.26.0`, is the minimum: a host
module that requires pg-sprite must declare at least that release, and `go mod tidy` raises
the host's `go` line to match. The `toolchain` line is the release pg-sprite's own CI and
release binaries are built with. It moves whenever a standard library advisory reaches
pg-sprite's build, its tests included, and it does not apply to a host module. A host builds
pg-sprite with its own Go, so the host has to pick up standard library fixes itself.

## Verb mapping (conceptual)

The decoupled [planner → router → executor](high-level-design.md) design exists partly to make
this mapping clean — the orchestrator's engine verbs line up almost one-to-one with the layers:

| Engine verb | `pg-sprite` responsibility |
| --- | --- |
| plan | **Parse → declarative diff (when applicable) → classify → route**; declarative desired DDL executes only in the rolled-back scratch environment for introspection, with no writes to the target schema; return an engine-neutral table change |
| apply | **Router + Executor**: run native changes **asynchronously**, and copy-and-swap changes when the run opens that route; return a refusal verdict for a change no route carries |
| progress | per-table rows-copied / total / percent / ETA / checksum state |
| stop / start | checkpoint and resume (slot + copy + applier state) |
| cutover | the gated atomic swap, taken as soon as the gates pass; an operator-gated deferred cutover is not in v1 ([D10](copy-and-swap-design.md#d10--cut-over-as-soon-as-the-gate-passes)) |
| volume | chunk-time / parallelism / throttle level (1–11) |
| cancel | abort and **guarantee logical-slot + shadow-table cleanup** |
| revert | only if the chosen executor supports it (Spirit declines this; see the [reversibility principle](design-principles.md#correctness-and-safety)) |

## The proposed SchemaBot-side contract

pg-sprite does not implement or import this interface today. **The proposed interface for the
SchemaBot-side adapter to implement** is `engine.Engine` in `github.com/block/schemabot/pkg/engine`:
`Name`, `Plan`, `Apply` (async), `Progress`, and the controls `Stop` / `Start` / `Cutover` /
`Cancel` / `Revert` / `SkipRevert` / `Volume` (1=slowest … 11=fastest). A PostgreSQL stub
already exists at `pkg/engine/postgres` (`postgres.New()`, methods currently return *"postgres
engine not implemented"*) with a compile-time `var _ engine.Engine` assertion — that stub is
where the adapter is filled in. (Re-verify these specifics against SchemaBot's current API when
the integration phase starts; they drift.)

**Verb → engine mapping (concrete):**

| `engine.Engine` method | `pg-sprite` implementation |
| --- | --- |
| `Name()` | a stable identifier, e.g. `"pg-sprite"` |
| `Plan` | run parse → declarative diff when applicable → classify → route — exported as `diffplan.Plan` in [`pkg/diffplan`](../pkg/diffplan/diffplan.go) (parse via `statement.ParseDesired`, connect via `dbconn.NewPool`, inputs named by `diffplan.Request{Schema, Desired}`); return a `PlanResult` whose `SchemaChange.TableChanges` are `engine.TableChange{Table, Operation (statement.StatementType), DDL, IsUnsafe, UnsafeReason, ExecutionMode, ModeReason}`; map a **not native-safe** refusal to `engine.ExecutionModeBlocked` with the refusal reason as `ModeReason` (see [execution-mode verdicts](#execution-mode-verdicts-and-direct-execution)). `diffplan.Plan` routes a foreign key on a partitioned table to `partitioned-foreign-key-build` from its text alone; for the preview to match the apply, call `migrate.AdmitPlanPartitionedForeignKeys` on the report and map a refused result to the blocked mode, as `migrate --desired --dry-run` does. Likewise call `migrate.AdmitPlanCopySwapRoute` with the `Options` the apply will take: a plan that routes a statement to copy-and-swap while `CopySwap.Enabled` is unset is refused whole at apply (`copy-and-swap-not-enabled`), and the preview must say so rather than report `execute` (`migrate.AdmitCopySwapRoute` is the same check for one imperative statement). To preview the apply's admission in full, call `migrate.AdmitPlanCopySwapPreflight` instead: it asks that gate and then runs the route's preflight once against the live table under those `Options`, as the apply's admission does, writing nothing, so a table shape, privilege, server, or free disk the route refuses ends the preview in the apply's whole-plan refusal. It takes the plan's `migrate.StoppedRun` from `migrate.ReadStoppedRun` (see [stopping, resuming, and starting over](#stopping-resuming-and-starting-over)). Unlike `AdmitPlanCopySwapRoute` it reads the live table, so hand it a pool on the role the apply will run as: the privilege check is about that pool's role, and a read-only plan-time role is refused where the apply's would not be. The checks of `CopySwap.Connection`, of whether the pool's sessions can read when they started, and of the pool's size stay the apply's. A pass is not a promise: the apply reads the preflight again for each copy-and-swap statement when it reaches it. A preflight that cannot finish returns an error beside the apply's failed result, which carries the plan and says nothing was executed; map it to "could not preview", never to admitted. For a table a copy-and-swap run is stopped on, the call reads the leftover shadow table's size, which waits up to the pool's `lock_timeout` for a session altering that shadow. A preview of one imperative statement that should end where the run ends calls the checks in the run's order, each with the `Options` the run will take: `migrate.RejectOwnExecutorAcks` before reading the index or type the statement names (the error the run's own executor returns for any acknowledgement on an index rename, an enum statement, or a `CREATE TABLE ... PARTITION OF`, so a statement naming an index or type that does not exist still ends in that error), then `migrate.CheckCopySwapAcknowledgements` (an error, as the run returns one, when `--restart` or `--block-writes` names another table or a restart meets a statement the route would not run; an index rename, an enum value add, an enum type create, and a `CREATE TABLE ... PARTITION OF` skip the table check, since the run hands them to their own executor first, and get that executor's error for either acknowledgement: `ErrIndexRenameAcknowledgement`, `ErrEnumValueAcknowledgement`, or `ErrCreatePartitionAcknowledgement`; a partition create the run's gate refuses, such as an unqualified one, is left to that refusal), `migrate.AdmitAllowDestructiveAck` and then `migrate.AdmitAcceptDefaultWriteWindow` when either acknowledgement is set (an error when it names another table; an index rename and an enum statement pass the second), `migrate.AdmitStoppedRun`, `migrate.AdmitDestructive`, `migrate.AdmitCopySwapRoute`, and then `migrate.AdmitCopySwapPreflight`, which runs the route's own read-only preflight (privileges, the table's shape with the environment preview beside a shape refusal, logical decoding for a live run, and the free disk declared in `CopySwap.FreeDiskBytes`) and returns the refusal the run gives |
| `Apply` | start the native executor asynchronously and return immediately — the synchronous core is exported as `migrate.Run` in [`pkg/migrate`](../pkg/migrate/migrate.go) (parse via `statement.ParseOne`, or `statement.ParseOneRemovingComments` to run a submitted statement with `--` or `/* */` comments as `migrate --alter` does: it blanks the comments, proves the parse tree unchanged, and marks the statement so `Run`'s verdict carries `CommentsRemoved` and names the statement by `Statement.Shown` — the submitted text with each comment closed up — rather than by the blanked text `Statement.SQL` returns; a host that reports a verdict it reached without `Run`, such as `Gate`'s or `AdmitDestructive`'s, passes it through `migrate.DiscloseCommentsRemoved` to do the same, and a host that builds a dry-run plan sets the report's `CommentsRemoved` from `Statement.CommentsRemoved`, which the fingerprint does not cover; read the flag from the statement the host parsed, since a statement `migrate` derives from it internally does not carry it; a commented statement from `ParseOne` makes `Run` return `statement.ErrCommentLoss`; gate via `migrate.Gate` before dialing unless `migrate.GateReadsCatalog` names the statement — a single-index `DROP INDEX`, whose refusal `Run` or `migrate.GateWithCatalog` completes from the index's kind; a `DROP INDEX` `GateWithCatalog` lets through is the proven drop of an unfinished partitioned build's leftover, which `migrate.RunsUnfinishedPartitionedIndexDrop` names and `migrate.PlanUnfinishedPartitionedIndexDrop` plans for a dry run, never a classify-and-route `DROP INDEX CONCURRENTLY` —; connect via `dbconn.NewPool`, policy via `migrate.DefaultOptions` tuned per table): one statement in, one `verdict.Verdict` out, with a three-shape contract — refusal (verdict, nil error), execution failure (failed verdict carrying the stable code and the committed prefix, plus the operational error), or an error with a zero verdict (stopped before executing). `Run` re-resolves the routing decision at execution time, so the adapter never trusts the stored plan-time verdict (see [execution-mode verdicts](#execution-mode-verdicts-and-direct-execution)). For the declarative flow the adapter does not iterate the plan itself: `migrate.RunDesired` takes the parsed desired schema, re-derives the convergence plan, and runs every planned statement back through `Run` — returning per-statement verdicts with committed-prefix semantics ([execution-model.md](execution-model.md)) — so plan-vs-execute drift and per-statement re-gating stay inside the engine, and the adapter can pin the reviewed plan with `ExpectedFingerprint` |
| `Progress` | per-table rows-copied / total / percent / ETA / checksum state |
| `Stop` / `Start` | checkpoint and resume (slot + copy + applier watermark). `Start` reads the row back through `checkpoint.Store.Inspect`, hands a non-terminal row to `schemachange.InspectResume`, and on `ResumeReconcile` runs `schemachange.Reconciler.Reconcile` before any stream reopens; the slot a reconcile returns in `Reconciled.Slot` is open and the adapter closes it. A reconcile that fails leaves the row in `reconciling`, which `InspectResume` answers as reconcile again, so repeating it is safe. How to classify each refusal is in [the resume path's refusals](#routing-the-resume-paths-refusals) |
| `Cutover` | the gated atomic swap, taken as soon as the gates pass; v1 has no operator-gated deferred cutover ([D10](copy-and-swap-design.md#d10--cut-over-as-soon-as-the-gate-passes)) |
| `Cancel` | abort and **guarantee logical-slot + shadow-table cleanup**; for a running concurrent index build the stop path is `progress.Tracker.CancelBuild`, whose outcomes the adapter maps with the [cancel outcome table](progress-report.md#cancelling-a-concurrent-index-build) — test for `ErrCancelNotDispatched` before any context error, and record the operator's cancel as possibly delivered only when that sentinel is absent. A partitioned unique index build has two stop paths, and both remove the build's `ON ONLY` indexes that no partition index is attached to before returning, under the tree's `ACCESS EXCLUSIVE` lock, which holds back new queries on the table for up to `lock_timeout`: `CancelBuild` stops the current partition's build and returns `cancelled-externally`, and ending the run's context returns `cancelled-by-caller` up to 10 s after the stop. Either leaves what `partitioned_index_cancel` lists ([a stopped unique build](partitioned-index-build-design.md#a-stopped-unique-build)) |
| `Volume` | map 1–11 onto chunk-time target / parallelism / throttle |
| `Revert` / `SkipRevert` | decline for the copy-and-swap path (like Spirit); only the expand/contract backend could honour them |

Connect through `dbconn.NewPool`, as `Plan` and `Apply` do: a pool from `dbconn.NewPool` drops a shadowing `pg_catalog` search_path entry on every session, while any other pool relies on each read being `pg_catalog`-qualified ([CO-9](invariants.md#co-9--decision-reads-resolve-to-the-real-catalog)). Either way, a read that runs under a path pg-sprite builds that lists the application schema is only as safe as its own qualification. The **Which pool** note under [what a live `Run` holds open](#what-a-live-run-holds-open) lists what holds on a pool built another way.

A refusal is a first-class planning verdict, not a delegation fallback: it includes the reason
and names a safer native alternative where one exists. The adapter maps that verdict to
`engine.ExecutionModeBlocked` at plan time; it never invokes pg-osc or another external copy
tool.

**Adapter design notes for the `Plan` row** (recorded here so they are not rediscovered at
implementation time):

- **Disposition mapping is safety-critical.** `DispositionRefuse` maps to execution mode
  `blocked`. `DispositionUnavailable` — the change needs a path its backend does not carry in
  this build — is *not* "this change is fine" and must also surface as `blocked`, never as a
  green plan a merge gate can pass. Pin this with a test at the adapter boundary, not just a mapping table.
- **Tell a refused desired file from a failure with `executor.IsDesiredFileRefusal`.** It
  answers from the closed set `migrate.DesiredFileRefusal` classifies (the parser's
  whole-file refusals, the planner's shape refusals, a change the diff does not derive, and
  a schema that does not exist), so an adapter that does not import `pkg/migrate` need not
  list the sentinels itself, and a refusal pg-sprite adds later is answered without an
  adapter change. A syntax error or a qualified name is an input error, not a refusal.
  `false` is not "retry": it also covers declines outside the set that the author fixes by
  editing the file (a foreign key to a table that does not exist or into a system schema, a
  policy that reads its table back, an untyped `schemadiff.ErrUnsupportedChange`), so an
  adapter that refuses those keeps its own check for them.
- **Plan needs a write-capable connection.** SchemaBot's plan path is generally understood as
  read-only against the target, but `diffplan.Plan` executes the desired DDL in an
  always-rolled-back scratch schema on the target database, so the engine role needs `CREATE`
  there and cannot use a hot standby (the live table is never written). This is a
  credential-posture question for every deployment — raise it while the adapter is a design,
  not during a least-privilege review.
- **The engine role's access is tiered and per-target.** Target databases routinely have
  their DDL owned by a role that is not the orchestrator's connection user; the engine does
  not need to *be* that owner — it needs membership in the owning role, plus schema
  `CREATE` and replication access depending on the strategy (the full contract, including
  what the role must *not* have, is [engine-role.md](engine-role.md)). The adapter surfaces
  this per target: each configured database names its engine-role credentials, and a target
  whose grants stop at Tier 1 can still run in-place changes while copy-and-swap refuses
  with the exact missing `GRANT`. `schemachange.CheckCopySwap` is the one call the adapter
  makes for the copy-and-swap route, as `pkg/migrate` does: it folds the privilege, shape,
  statistics access, and environment checks and returns the `CopySwapTarget` every writing
  step requires. An adapter that composes the checks itself calls
  `preflight.CheckCopySwapStatisticsAccess` after `CheckCopySwapShape` and before
  `CheckCopySwapEnvironment`; the fold skips it for a run that only finishes a committed swap,
  which renames no statistics object. When the fold refuses the shape, the environment check has
  not run; an adapter that wants the server's shortfalls in the same report calls
  `preflight.PreviewCopySwapEnvironment`, which reads settings and the replication views
  without a proof or a lock and mints nothing, as `migrate.Run` does for its `advisory`
  causes. For a
  live run, pass in `CopySwapEnvironment.SlotLagCeilingBytes` the ceiling the catch-up will
  enforce: the disk check counts it beside the shadow, zero counts
  `preflight.DefaultSlotLagCeiling` (the catch-up's default), and a negative value is
  refused. Between the shape and the environment check it fills `CopySwapEnvironment.Held`
  from `schemachange.MeasureResumeHeld` (the shadow's and the slot's sizes, read from the
  server, zero for a fresh run), so a resume is asked only for what is left to grow. A
  `cutover` row whose swap the catalog shows committed — the read `InspectSwapped` makes —
  is reported as `Held.SwapCommitted`, and the disk check then asks for neither the copy's
  headroom nor the slot lag ceiling: the run that finishes it builds nothing and decodes no
  WAL, it only drops the slot, drops the retained source (or under `KeepOld` takes its
  write fence off), and saves `done`, so a volume tight because the retained source is
  still on it admits the cleanup. For the same reason the finish is asked for no free
  replication slot, and for one free WAL sender while its slot stands (`Held.Slot`), since
  dropping that slot dials one replication connection; once the slot is gone it is asked
  for none. The target it returns reports `FinishesCommittedSwap`,
  and a `Runner` handed it refuses with `finish-admission-stale`, writing nothing, when the
  row it finds under its lock asks for more than that cleanup. A `cutover` row whose swap
  did not commit, or whose outcome that read cannot call yet, is measured as any other
  resume: a swap that rolled back verifies and swaps again over the shadow, and a retained
  source renamed away or under another owner is refused by the run
  (`cutover-relation-replaced`) once the disk check passes. The check takes no statement,
  so at plan time, on a table with a stopped row, it describes that row's run: a different
  statement is refused by the run as `resume-row-mismatch`, and its own copy was not
  measured.
  `preflight.CheckCopySwap` runs the same four checks without that measure, so it asks a
  resume for the whole requirement again. Pass `schemachange.CopySwapRestart` for a run
  with `RunOptions.Restart` set and `schemachange.CopySwapResume` for every other run; the
  zero value is refused. A restart is checked as a fresh run with `Held` zero, because its
  discard has not freed what the stopped run holds when the preflight runs, and counting it
  would ask for less than the run will have. The call writes nothing, so it is safe before
  the first write; it may wait under its context on a lock on the shadow while it measures
  it. Measure the free disk right before the call: a target checked at plan time is a
  forecast, and the apply checks again. A resume whose own slot still stands is asked for no
  free replication slot, since it reopens the stream on that slot or, in a reconcile, drops it
  before it creates the replacement. A resume that only finishes a committed swap is asked
  for no free slot either, and for one free WAL sender while its slot stands. Do not rebuild
  that chain by hand. How to classify each refusal of these checks is in
  [refusal-classes.md](refusal-classes.md#copy-and-swap-refused-keyed-on-copyswaprefusalcause).
  A shape refusal is a `*preflight.UnsupportedCopySwapShapeError`; its `Cause` is the first
  shape cause and its `Causes` lists every one the table has, each with `Detail` and
  `NextStep`, so a host shows them all from one run. Its `NoPrimaryKey` is
  true when the first cause is `copy-and-swap-pk-unsupported` because the table has no primary
  key at all, the one case where adding a key online is the next step.
- **Fan-out is per table.** A `DesiredSchema` is one `CREATE TABLE` plus its indexes, while
  SchemaBot's declarative roots are directories of many tables: the adapter loops `Plan` per
  table and merges into one `PlanResult`. One pool serves the whole fan-out (`Plan` does not
  close it), but each table costs one scratch transaction per plan, and cross-table ordering
  is the adapter's responsibility.
- **So is the set of tables.** A live table with no desired file is invisible to a per-table
  diff, and under a declarative model its only convergence is `DROP TABLE`. pg-sprite never
  plans one, so there is no `verdict.Verdict` to map. The adapter enumerates the namespace's
  live tables itself with `schemadiff.ListManagedTables`, the catalog query `pull` uses. Its
  exclusions are explained under
  [Deliberately operator-owned](capabilities.md#deliberately-operator-owned); the engine's
  own copy-and-swap tables are among them
  ([The engine's own tables in a host's table listing](#the-engines-own-tables-in-a-hosts-table-listing)).

  The objects no desired file can declare are listed by
  `schemadiff.ListUnmodeledObjects`: sequences no serial or identity column carries,
  views, materialized views, foreign tables, partitions, domains, standalone composite, range, and
  base types, collations, functions, operators, operator classes and families, text
  search configurations, dictionaries, parsers, and templates, conversions, triggers,
  rules, and extended statistics, each by kind and name, sorted the same on every
  server. Extension members come with their extension and are not listed, and neither
  are objects outside any schema, such as event triggers and publications. A type in
  the schema is named unqualified inside a function's or operator's name, whatever the
  session's `search_path`. A database built from the pulled files lacks every
  one of them, so an initial pull reports them for the owner to create outside the
  desired files rather than leaving them out without a word. A sequence an application
  calls with `nextval` itself is the common case: the files build the tables, and the
  first insert fails because the sequence does not exist. A trigger is another: the
  files build the table without it, so whatever the trigger maintained stops being
  maintained.

  Enum types are modeled, so an initial pull writes each one as a desired file of its
  own: `schemadiff.ListEnumTypes` lists a schema's enum types with their labels in sort
  order, leaving out extension members, and `schemadiff.RenderEnumType` writes one as
  the `CREATE TYPE ... AS ENUM` file that `statement.ParseDesiredFile` admits. Without
  it, a database built from the table files fails on the first column whose type is
  the enum.

  For each undeclared table the adapter synthesizes an `engine.TableChange` that drops it:
  `IsUnsafe`, with a data-loss `UnsafeReason`, behind the same unsafe acknowledgment as
  SchemaBot's MySQL path. It records the table's definition at plan time with
  `schemadiff.DroppedTableDefinition` and runs the acknowledged drop with
  `executor.ExecuteDropTableWithProgress`, which refuses if the table changed since the
  review. Pass the step's tracker: while a reader or writer holds the table, progress
  names the holder the drop waits for outside the lock queue, and cancelling the step's
  context during that wait ends it before the drop requests the table's lock, so the
  table stays. `executor.ExecuteDropTable` runs the same drop untracked.
  To keep the table recoverable for a while instead, as SchemaBot's pending-drops
  quarantine does for MySQL, call `executor.ExecuteQuarantineTableWithProgress` with a
  quarantine schema name the adapter chooses and records, at most 63 bytes and borne by
  no schema. It makes the drop's checks under the same lock and refuses where the drop
  would, then creates that schema and moves the table into it, keeping the table's own
  name and the names of the indexes, owned sequences, and extended statistics that move
  with it, so two quarantined tables of one name never collide. The live schema is left
  as the drop would leave it: the table's foreign keys to other tables are dropped in the
  same transaction, so the tables they referenced take deletes and updates as if it were
  gone, and a cascading delete no longer reaches the quarantined rows. The role needs
  `CREATE` on the database; it owns the new schema, which grants nothing to other roles,
  so they lose sight of the table until it is restored. A schema that already exists is
  refused as `quarantine-schema-exists`.
  The quarantine records nowhere which foreign keys it dropped, so at plan time the adapter
  also stores `executor.QuarantinedForeignKeys` of the model it rendered the definition
  from, each key's name, definition, and referenced schema, beside the definition and the
  quarantine schema. The restore adds each key to the table in that schema, even when a
  table of the same name appears earlier on the search path while the table is quarantined.
  Restoring is `executor.ExecuteRestoreQuarantinedTable` with those keys: under the same
  holder wait, lock budget, and retries as the drop, it moves the table and its statistics
  objects back, adds each key `NOT VALID` in the same transaction, then validates each in a
  bounded step of its own. A name taken in the schema meanwhile is refused as
  `quarantine-restore-name-taken`, moving nothing. A validation that fails, on a row whose
  referenced row was deleted meanwhile or on its budget, leaves the table restored and the
  key `NOT VALID`, as `quarantine-restore-foreign-key-not-valid`; each
  `*executor.RestoredForeignKeyNotValidatedError` names one key and carries the server's
  error, and the operator corrects the rows and validates the key. When several keys fail
  the error joins one per key: `errors.As` reaches only the first, so an adapter that
  records every key to revisit walks the join's `Unwrap() []error`. The empty quarantine
  schema stays. Removing the table after retention is `executor.ExecutePurgeQuarantine`:
  under the same bounded lock attempt it refuses, dropping nothing, a table that has become
  a partition or an inheritance child of another table, whose rows that table holds
  (`dropped-table-has-parent`, as for the drop), a quarantine schema that holds anything
  beside the table and what goes with it (`quarantine-not-empty`), and a table something
  depends on, such as a view in another schema that reads it
  (`dropped-table-has-dependents`, as for the drop), then runs `DROP TABLE` and
  `DROP SCHEMA`, both without `CASCADE`, in one transaction. After a
  `*CommitOutcomeUnknownError` or on a replay, read where the table is: after a quarantine,
  if `<quarantine>.<table>` exists the move landed; after a restore, if `<schema>.<table>`
  exists the move back landed, with its keys `NOT VALID` until validated; after a purge, if
  the schema `<quarantine>` is gone the purge landed. A table in neither schema was dropped
  some other way. What to do after each of these codes is in its row of the
  [outcome codes](execution-model.md#outcome-codes).
  Store the rendered string, not the model: the model's JSON leaves out
  `IncomingForeignKeys` and `TableDependents`, so it does not render back to the same
  definition. Never render it again just before the drop, which would compare the table
  with itself. `verdict.ReasonDestructiveChange` is not reused for the row: that reason is scoped to a
  plan pg-sprite produced.

  `migrate.PreviewDropTable` and `migrate.RunDropTable` are the other entry point, the
  one `migrate --drop-table` uses. Pick by what the review stores. An adapter that stores
  the definition at plan time runs `executor.ExecuteDropTableWithProgress` with it, as
  above. An adapter that stores only the preview's `Fingerprint` passes it to
  `RunDropTable` as `DropTableRequest.ExpectedFingerprint`: the run renders the
  definition again, but it refuses unless the fingerprint of what it read, which covers
  the table's oid and definition, is the reviewed one, so rendering again compares the
  table with the review, not with itself. `RunDropTable` also refuses a table with a
  stopped copy-and-swap run, that run's shadow or retained source, and a table in the
  engine's own schema, which `ExecuteDropTable` does not check.

  Onboarding follows from the rule: an existing database is entirely undeclared tables, so
  the adapter declares them first (`pull` writes one desired file per table) or scopes
  which namespaces it owns.
- **Store the whole `plan.Report`, not just its statements.** Engine-specific fields
  (`ServerVersion`, `Fingerprint`, `TableExists`, `Disposition`) ride in
  `SchemaChange.Metadata`. `plan.Fingerprint` is deterministic across front doors, so it is
  exactly the re-plan comparison SchemaBot needs when a PR head moves and it must decide
  whether the new plan differs materially from the one an operator approved.

**Registration / selection.** The orchestrator core is `pkg/tern`; `tern.NewLocalClient` has
built-in branches for `storage.DatabaseTypeMySQL` (Spirit) and `storage.DatabaseTypeVitess`
(PlanetScale), and looks up everything else in `LocalConfig.EngineFactories[type]` (an
`EngineFactory func(LocalConfig, *slog.Logger) (engine.Engine, error)`). Server embedders
register via `serve.WithEngine(databaseType, factory)` so the core doesn't import the engine
package. Landing this is one of:

- register a `postgres` `EngineFactory` (no core changes), or
- add a built-in branch + a `storage.DatabaseType…`/`storage.Engine…` constant + a
  `tern.proto` `enum Engine` value and its `engineNameToProto` mapping.

**Optional capability interfaces** (type-asserted by `LocalClient`):

- `engine.ExternallyAuthoritativeProgress` — return `true` only if progress is read from
  durable state any instance can query (PlanetScale returns `true`).
- `engine.DeferredCutoverSignalChecker` — `DeferredCutoverSignalExists` for durable
  deferred-cutover recovery (Spirit implements it).
- `engine.Drainer` — `Drain()` to flush in-flight background work on sequential resume.

### Routing the create path's refusals

A greenfield desired file — the table does not exist on the target — has no single routing
class, and an adapter must not fold its outcomes into one arm. The plan resolves
shape-decidable author errors before the apply window, and `migrate.RunDesired` re-checks
them when admitting execution. A greenfield run resolves to one of these outcomes:

| Outcome | Routing class |
| --- | --- |
| Executed | The table and its indexes exist; a rerun converges to an empty plan |
| `create-collision` refusal | **Re-plan, then fix the occupant**: the table name or a claimed index, constraint-index, or sequence name is occupied. Re-diff the live catalog to see what holds it; re-planning alone reproduces the refusal — drop or rename the occupant, name a constraint's index explicitly, or for a sequence use an explicitly named sequence or a non-serial column. Never blindly retry |
| `insufficient-privileges` refusal (`*preflight.PrivilegeError`, `Tier == TierCreateTable`) | **Operator provisioning action**: the role needs the exact `GRANT` the error carries — not a desired-file fix, and not retryable until granted |
| `insufficient-privileges` refusal (`*preflight.PrivilegeError`, `Tier == TierPlan`) | **Operator provisioning action**: the role lacks `CREATE` on the database, which every declarative plan needs for its scratch schema. The error carries `GRANT CREATE ON DATABASE …`. The plan itself is refused, for an existing table as for a new one, and nothing ran |
| Plan/admission refusal (`unsupported-statement`) | **Author action**: the desired file states a shape the create path refuses; retrying unchanged cannot succeed. The [plan report](plan-report.md) (`format_version` 3 and later) names the shape as the refused statement's typed `cause` — read that field rather than matching the executor's sentinels or the verdict's prose |
| `create-name-mismatch` failure (exit 1, `failed_step` 1) | **Operator action on a table that now exists**: the `CREATE TABLE` committed but a claimed first-choice constraint-index or sequence name went to an occupant inside the probe's window, so the server suffixed it. The executor leaves the table; an operator frees the claimed name and renames the owned relation to it, or drops the table, then re-diffs. A rerun does not re-enter the create path: it diffs the live table, and converging the suffixed relation onto its claimed name is a constraint drop the planner refuses as `destructive-change` (a suffixed sequence is a sequence change the planner does not converge), so nothing runs until the operator acts |
| `create-names-unverified` failure (exit 1, `failed_step` 1) | **Operator action on a table that now exists**: the `CREATE TABLE` committed but the read of the names the table owns did not complete, so the claims are unproven — not failed. An operator compares the table's constraint-index and sequence names against the desired file, renames or drops, then re-diffs; a rerun diffs the live table exactly as above |
| `insufficient-privileges` refusal naming a create owner that does not exist | **Operator configuration action**: `Options.CreateOwner` names a role the server does not have. Nothing ran; create the role or correct the configured owner. Not retryable until one of those changes |
| `create-owner-mismatch` failure (exit 1, `failed_step` 1) | **Operator action on a table that now exists**: the `CREATE TABLE` committed under `SET LOCAL ROLE`, but its catalog owner is not the configured `CreateOwner`. The executor never repairs ownership; an operator inspects, transfers with `ALTER TABLE ... OWNER TO`, or drops, then re-diffs. Permanent: a blind rerun finds the name occupied and reports a `create-collision` instead of the ownership fault |
| `commit-outcome-unknown` failure (exit 1, `failed_step` 1) | **Operator inspection before any retry**: the `CREATE TABLE` step's `COMMIT` did not return success, so the table may or may not exist. Inspect the catalog for it; if it exists, re-diff (a rerun diffs the live table, as above), and if not, the create can run again |
| `create-owner-unverified` failure (exit 1, `failed_step` 1) | **Operator action on a table that now exists**: the `CREATE TABLE` committed but the read of its owner did not complete, so the owner is unproven — not wrong. An operator compares the table's owner against the configured one (`\dt` shows it), then re-diffs |

Greenfield refusals have deterministic precedence: a decidable shape refusal comes before the
table-absence and privilege checks because it needs no connection.

Only the plan/admission refusal is an author error. An adapter that surfaces every
greenfield refusal as "fix your desired file" gives operators the wrong instruction for the
collision and privilege rows, and the two failure rows are not refusals at all — a table now
exists. A create that failed mid-sequence follows the
[committed-prefix contract](execution-model.md#the-committed-prefix) — the closing
paragraph of this section says what that means for the gate: it stays closed until the
live catalog is re-diffed; the failed run is never a no-op.

The greenfield `CREATE TABLE` path is a fixed call order, all inside the apply session:

1. `statement.ParseDesired` — parse and validate the desired file (refuses
   `CONCURRENTLY` and qualified names, including a qualified `REFERENCES` target).
2. `preflight.CheckTableAbsent` — mint the `AbsentTarget` proof for the table name.
3. `preflight.CheckCreatePrivileges` — mint the `CreationRole` proof for the target schema.
   Its `SchemaTableOwners` lists the roles that own the schema's existing tables, so a caller
   can warn when the new table's `Owner` is none of them.
4. `executor.ExecuteCreate` — consume both proofs, admit the set, probe `pg_class` for every
   index, constraint-index, and sequence name the set claims, then run the set.

For the shapes the create path admits, the plan's `exec_sql` is the statement as written —
the plain `CREATE TABLE` and index builds this path runs, with each build's decision
reclassified `metadata-only`; it never substitutes `CONCURRENTLY` for an index on the table
born in that run.

`migrate.RunDesired` runs this sequence itself when the plan is greenfield — the adapter
does not assemble it and must not mint either proof separately (a proof minted outside the
executing session proves nothing about it). The order decides which refusal wins when more
than one check would fail. The table name is checked first, so an occupied **table** name
refuses as `create-collision` even when the role also lacks `CREATE` — the collision is the
more actionable message (the change is not a create at all) and absence is the cheaper
check. Claimed **index** names are probed last, inside `ExecuteCreate`: an occupied index
name with a role lacking `CREATE` surfaces as `insufficient-privileges`, and the index
collision appears only once the grant is in place.

Both proofs share one rule the adapter must respect: they are **minted inside the apply
session and consumed there** — never serialized into `SchemaChange.Metadata`, carried across
the plan/apply boundary, or reused across retries. Absence or privilege at plan time proves
nothing about apply time; the executor re-verifies inside the session that runs the
`CREATE`, the same way ST-7 re-verifies a `PreflightedTable`.

Each refusal from the preflight checks maps to a different orchestrator action — route
them, don't retry them uniformly:

| Refusal | What it means | Orchestrator action |
| --- | --- | --- |
| `ErrRelationExists` / `ErrTypeExists` (grouped by `preflight.IsNameOccupied`) | The name is already taken — this is not a create, it's a change to something that exists | Route to the diff/alter path, not to a failure state |
| `ErrSchemaNotFound` | The qualified schema does not exist on the target | Operator action (create the schema or fix the desired file); retrying cannot succeed |
| `ErrNoCreationSchema` | Unqualified name and the role's `search_path` yields no creation schema | Caller configuration: schema-qualify the name or fix the role's `search_path` |
| `*preflight.PrivilegeError` (`Tier == TierCreateTable`) | The role lacks `CREATE` on the schema (or `USAGE` reaching it); the error carries the exact missing grant | Operator action: provision the named `GRANT`, then retry |

`ExecuteCreate`'s own refusals and failures carry the same routing discipline
([outcome codes](execution-model.md#outcome-codes)). The four shape refusals are also decided
in the plan, where the refused statement's `cause` names the shape
([create-shape causes](execution-model.md#create-shape-causes)); the apply-time sentinel is
the re-check, not the first notice:

| Outcome | What it means | Orchestrator action |
| --- | --- | --- |
| `ErrDuplicateCreateName` (`duplicate-create-name`) | The desired set claims one relation name twice — including a predicted implicit constraint-index name; refused in the plan and re-checked at apply, nothing ran | Fix the desired file; retrying unchanged cannot succeed |
| `ErrPartitionOfUnsupported` (`partition-of-unsupported`) | `PARTITION OF` binds to a live parent the absence proof does not cover; refused in the plan and re-checked at apply | Fix the desired file; out of the create path's scope |
| `ErrIfNotExistsUnsupported` (`if-not-exists-unsupported`) | `CREATE ... IF NOT EXISTS` succeeds as a name-only no-op over a relation it cannot vouch for — the opposite of the absence proof's fail-closed contract; refused in the plan and re-checked at apply, nothing ran | Fix the desired file: state the plain `CREATE`; the absence check owns collision handling |
| `ErrUnsupportedCreateStep` (`unsupported-create-step`) | A desired statement is not a shape the create path can run; refused in the plan and re-checked at apply | Fix the desired file |
| `ErrCreateCollision` (`create-collision`) | A claimed index, constraint-index, or sequence name was already occupied, or a concurrent writer took a needed name after the absence checks | Re-diff the live catalog to see what holds the name, then drop or rename the occupant, name a constraint's index explicitly, or for a sequence use an explicitly named sequence or a non-serial column — re-planning alone reproduces the refusal; never blindly retry the create |
| `ErrCreateNameMismatch` (`create-name-mismatch`) | The `CREATE TABLE` committed, but a predicted constraint-index or sequence name the desired file claimed went to an occupant inside the probe's window and the server chose a numbered name, or no relation holds it because the server chose differently than predicted; `*CreateNameMismatchError` lists the `Missing` claims and the `Unclaimed` names the table owns instead | **Refuse-and-leave — the table exists**: surface the mismatch to the author as a failed apply. A rerun re-diffs the live table rather than re-entering the create path, and converging the suffixed relation is a destructive drop the planner refuses — so nothing runs until an operator frees a claimed name an occupant took and renames the owned relation to it, or drops the born table (the only remedy when no relation holds the claimed name); then re-diff |
| `ErrCreateNamesUnverified` (`create-names-unverified`) | The `CREATE TABLE` committed but the read of the names the table owns did not complete, so the claims are unproven; the read's own failure — a cancelled context, a lost connection, a table no longer at its name — is the cause in the chain, never the code | **Refuse-and-leave — the table exists**: an operator compares the table's constraint-index and sequence names against the desired file by hand (`\d` shows them), renames or drops, then re-diffs; a rerun re-diffs the live table exactly as for a mismatch |
| `ErrCreateOwnerMismatch` (`create-owner-mismatch`) | The `CREATE TABLE` committed under `SET LOCAL ROLE` but its catalog owner is not the `Options.CreateOwner` the proof named; `*CreateOwnerMismatchError` carries `Expected` and `Actual` | **Refuse-and-leave — the table exists**: the executor never repairs ownership. Surface both owners; an operator transfers or drops, then re-diffs. Permanent — do not retry |
| `ErrCreateOwnerUnverified` (`create-owner-unverified`) | The `CREATE TABLE` committed but the read of its owner did not complete; the read's own failure is the cause in the chain, never the code | **Refuse-and-leave — the table exists**: an operator compares the table's owner against the configured one, then re-diffs |
| `preflight.ErrCreateOwnerNotFound` (surfaced as an `insufficient-privileges` refusal) | `Options.CreateOwner` names a role the server does not have; decided before anything runs | **Operator configuration action**: create the role or correct the configured owner; not retryable until one changes |

Before the first step, `ExecuteCreate` probes `pg_class` in one schema-scoped catalog
snapshot for every relation name the desired file states — explicit `CREATE INDEX` names
and the names the server chooses, in a schema that holds none of them, for implicit
constraint indexes and column-owned sequences: numbered where the statement's own names
coincide, and one name for constraints that build one index. Names
the server invents rather than names the desired file states, such as an unnamed `CREATE
INDEX ON t (v)`, are outside this coverage because the probe has nothing to check.
`CheckTableAbsent` separately covers the table relation and composite type. Duplicate-name
SQLSTATEs backstop races for explicit names. For server-chosen names, the probe narrows the
race to the time-of-check window; the owned-name verification below catches a name taken
inside it.

`preflight.LookupOwnedRelationNames` reads the constraint-index and column-owned-sequence
names a table actually owns — whether the server invented them or the desired file named
them — so a caller can compare them against the names a create claimed; foreign keys do
not contribute the indexes they borrow from the referenced table. `ExecuteCreate` runs
that comparison itself inside step 1, after its `CREATE TABLE` commits: a claimed
predicted name the table does not own is a `*CreateNameMismatchError` (sentinel
`ErrCreateNameMismatch`, code `create-name-mismatch`) wrapped in a `SequenceStepError`
at step 1, and the executor leaves the born table in place rather than dropping a relation
it cannot prove nobody has started to use. A read of the owned names that does not complete
is the same step-1 failure wrapped in `ErrCreateNamesUnverified` under its own code,
`create-names-unverified`, with the read's own failure as the cause in the chain — never a
pass, and never a mismatch it could not observe.

A `create-collision` can identify a name the table needs — an index, constraint index, or
sequence — rather than the table name itself.

A failed create is not rolled back wholesale: each step committed in its own bounded
transaction, so the steps before the failure remain
([the committed prefix](execution-model.md#the-committed-prefix)). A rerun's absence check
then refuses with `ErrRelationExists`, and the gate stays closed until the declarative
front door re-diffs the live catalog and converges the remainder — the orchestrator never
assumes the failed run left nothing behind.

### Creating a change's new objects in one transaction

When a change creates several new objects in one schema, such as an enum type and the
tables that use it, or tables whose foreign keys reference each other, a caller can create
them all with `executor.ExecuteCreateSet` instead of one `ExecuteEnumTypeCreate` or
`ExecuteCreate` per object. The set commits whole or not at all, so a failure part-way
leaves the schema as it was, and a fresh plan sees none of the set's objects instead of a
committed prefix to converge.

The caller mints the same proofs as for each object on its own: one
`preflight.CheckTypeAbsent` per type, one `preflight.CheckTableAbsent` per table, and one
`preflight.CheckCreatePrivileges` for the schema, then passes them in an
`executor.CreateSet`. Before the transaction begins, the executor:

- checks every proof against the schema the creation role was verified in;
- admits each table's desired file as `ExecuteCreate` does;
- refuses with `ErrDuplicateCreateName` when two members claim one name, including an enum
  type named after a table of the set, whose row type takes that name;
- refuses with `ErrCreateSetRowTypeColumn` a column declared with the row type of another
  table of the set, since the type it would get depends on which table runs first;
- orders the tables so each comes after the tables of the set it references, whether the
  foreign key leaves the table unqualified or names the set's schema, and refuses a cycle
  among them with a `*statement.ForeignKeyCycleError` (a self-reference is not one);
- probes `pg_class` for every name the set claims.

A foreign key to a live table holds `SHARE ROW EXCLUSIVE` on that table until the commit.
To keep that hold short, the tables that reference a live table, and the tables that
depend on them, run after every other table of the set. Each attempt first waits out the
long-lived writers of each live table the set references, so a retry waits again for a
writer that arrived during the attempt before it.

The transaction runs the types first, then each table's statements. After the last
statement, and before it commits, it reads every object back: each type is an enum with
the file's labels, each table owns every predicted name it claimed and reaches only
extension objects in an extension schema, and every object belongs to the creation role.
Reading back after the last statement catches a change that an event trigger fired by any
of the set's statements made to any of its objects. Any failure rolls the set back. A
failed statement is a `*executor.CreateSetStepError` naming its position; a collision with
a name taken after the probe is `ErrCreateCollision`; a lock timeout retries the whole set
under the `RetryPolicy`; and a failed commit is a `*executor.CommitOutcomeUnknownError`.

A set that creates an enum type can also add columns of that type to tables the target
already holds, so a change that creates a type and uses it on an existing table commits both
or neither. Each change is an `executor.CreateSetAlter`: a `preflight.CheckTable` proof for
the table and the `ALTER TABLE` statement, which must target that table in the set's schema
(ST-7). The executor admits only an `ALTER TABLE` that adds columns, with no `IF NOT EXISTS`,
constraint, generated value, or default that is not a constant, and no `NOT NULL` without a
default. The changes to each table, taken together, must add at least one column of a type
the set creates, so a plain column in its own `ALTER TABLE`, as the differ writes one per
column, runs beside the new type's column. Before the set runs, the
server then proves each column adds on the catalog alone, with the add-column probe the
planner uses (`preflight.AddColumnRewrites`), so a column whose type rewrites the table,
such as a domain with a `CHECK`, is refused too. Anything else refuses with
`ErrCreateSetAlter` before anything runs, since it would scan or rewrite the table, or build
an index, while the set holds the table's lock. An `IF NOT EXISTS` would leave a column
already there in place, whatever its type. The changes run after every table, as the
session's own role rather than the creation role, under the schema then `public` as their
search path. Adding a column takes `ACCESS EXCLUSIVE`, so each attempt first waits out the
altered tables' long-lived readers and writers.

`executor.PlanCreateSet` returns the statements in the order the set runs them, and the
tables in that order, from the types and desired files alone, without a database. It is
how a planner shows the reviewed sequence. It refuses everything execution refuses from
the statements alone: a duplicate type or table, two members that claim one name
(`ErrDuplicateCreateName`), a type named after a table, a row-type column, a type in
another schema (`ErrInvariantViolation`), and an empty set.
`executor.PlanCreateSetWithAlters` does the same for a set with changes to live tables,
which it lists last and admits as execution does from the statements alone; the server's
proof runs at execution.
`executor.PreviewCreateSet` runs the same transaction, readback included, and rolls it
back. Its report lists the same statements in the same order.
`executor.ExecuteReviewedCreateSet` takes either list as the reviewed sequence and compares
it with the sequence the set would run before any DDL; a difference in content, order, or
count refuses with `ErrCreateSetPlanChanged`. The `WithProgress` variants report each
statement to a `progress.Tracker`.

### Routing the resume path's refusals

`Start` on a copy-and-swap target is two reads and, when the second says so, one write:
`checkpoint.Store.Inspect` for the row, `schemachange.InspectResume` for the mode, and
`schemachange.Reconciler.Reconcile` when the mode is `ResumeReconcile`. The row's phase is
dispatched first — `Phase.Terminal()` has nothing to resume, `cutover` is `InspectSwapped`'s
question — and only then is the slot read. Both `InspectResume` and `Reconcile` refuse with a
`*RefusalError` keyed on `RefusalCause`; each cause means a different action, so route them.
Route on `RefusalCauseOf(err)`, not on the sentinel: every refusal answers
`errors.Is(err, ErrInvariantViolation)`, the `environmental` ones below included, so an adapter
that tests the sentinel first would send an operator-dropped shadow or a held slot down its
"report a bug" path. The class each cause carries is the
[refusal-classes table](refusal-classes.md#shadow-operation-refusals-keyed-on-refusalcause):

| Refusal | What it means | Orchestrator action |
| --- | --- | --- |
| `resume-row-terminal` | The row is `done` or `failed`; there is no run to resume. From a `ReplaceDone` run, a `done` row whose `KeepOld` retained source still stands is refused this way too, wrapping `*schemachange.RetainedSourceError` with the retained source's schema and name | Report the recorded outcome; a new run needs `Store.Delete` of the row the caller was shown, and with a `*RetainedSourceError` (`errors.As`) the retained source dropped first, which ends the rollback window |
| `resume-row-cutover` | The row says a swap began and nothing says how it ended; neither a clean resume nor a reconcile may touch the slot or the shadow until that is known. The refusal is answered before the slot is read, so it says nothing about whether the slot survived | Call `InspectSwapped` first; a committed swap continues from `DropOldTable`. A rolled-back swap (`ErrNotSwapped`) is a run still catching up: write the row back to `catching_up` and call `InspectResume` again — it answers clean when the slot is intact, and reconcile when the slot was lost during the cutover window, in which case `Reconcile` repairs the gap before the cutover is retried |
| `restart-swap-committed` (from `Runner`, with `RunOptions.Restart`, and from `Runner.Discard`) | A run asked to start over, or a discard, met a `cutover` row whose swap the catalog shows committed: the shadow already bears the source's name, so there is nothing to discard and the change is past the point of starting over. Nothing is written | Run the same statement without the restart; `InspectSwapped` answers that the swap committed and the run finishes from `DropOldTable` — drops the slot of a live run, drops or keeps the retained source, writes the row `done` |
| `finish-admission-stale` (from `Runner`) | The target was admitted only to finish a committed swap, with no disk space asked, and the row the run found under its lock asks for more: none, a `done` row, a row a restart discards, or a row whose swap has not committed. Nothing is written | Call `CheckCopySwap` again, which measures the row as it is now, and run on the new target |
| `resume-row-mismatch` | The row is for another table, names another slot, or (in `Reconcile` and `Runner`) carries another statement's shadow name, fingerprints, or shadow proof (a row whose shadow fingerprint matches and whose source alone changed, or was dropped and created again, is `resume-source-changed` instead, from `Reconcile` and `Runner` alike); from `Runner` also a row whose recorded statement is not the one `Run` was given, compared as parsed, or a row that records no statement | Configuration or operator action: the target and the row disagree; retrying cannot succeed. A caller that means a second, different change on the same table deletes the row (`Store.Delete`) — and drops the shadow and the fence — first. When the row names the shadow under the derived name and that shadow changed since the build, the refusal also wraps a `*schemachange.StandingRunError` naming what the stopped run leaves, which `RunOptions.Restart` or `Runner.Discard` (`--restart SCHEMA.TABLE`, `pg-sprite discard SCHEMA.TABLE`) drops |
| `resume-source-changed` (from `Runner` and `Reconcile`) | The row still describes the shadow under its name, but the source changed since the build — dropped and created again under its name, or a column, constraint, index, storage parameter, or column-owned sequence, or the owner, grants, policies, comment, or other metadata the swap carries — by something other than the engine, so the run cannot resume. Nothing is written; the refusal wraps a `*schemachange.StandingRunError` (`errors.As`) naming the shadow, its `Hold` (`replication-slot`, with the slot and publication, or `write-fence`), and the row's phase | Operator decision, no retry: start over with `RunOptions.Restart` (`CopySwapOptions.Restart`, `--restart SCHEMA.TABLE`), which builds a fresh shadow from the source as it is now and keeps the change made by hand, or abandon the run with `Runner.Discard` (`pg-sprite discard SCHEMA.TABLE`). A slot retains WAL until one of them runs. A run the cutover gate stopped on `cutover-schema-drift` or `cutover-fidelity-drift` carries the same `StandingRunError` and the same remedy |
| `shadow-statement-target` (from `Runner`, on resume) | The statement `Run` was given names another table than the proven target, caught before the row's statement is compared with it | Configuration: the statement and the target disagree; retrying cannot succeed |
| `resume-row-decoding` (from `Runner`) | The row is one neither kind of run writes: it names a slot without a publication or a publication without a slot, or names neither and is in `catching_up` or `reconciling` | Operator action on the row; retrying cannot succeed. A row the other kind of run wrote is `resume-mode-mismatch` |
| `resume-mode-mismatch` (from `Runner`) | The row was written by the other kind of run: a target proven without logical decoding (`BlockWrites`) was handed a live run's row, which names a slot and publication and has no slot this run could continue it with; a target proven for decoding was handed a row that names neither, a run's that blocked writes, whose source was fenced, not captured. Nothing was written; the stopped run's fence or slot stands as it was. The `pkg/migrate` verdict names the CLI flag to add or drop and `pg-sprite discard`, and reports `writes_blocked` when the catalog shows the stopped run's fence standing | Run the same statement again in the stopped run's mode — `BlockWrites` naming the table for a run that blocked writes, empty for a live run — to finish it, or `Runner.Discard` to abandon it; the row, not the caller, decides the mode a resume takes |
| `shadow-unrecorded` (from `Runner`) | A relation bears the target's derived shadow name and no row records a run for the target | `DropShadow` the leftover and run again, or run again with `RunOptions.Restart`, which drops it under the run's lock first; a relation the engine did not make is an operator's to rename |
| `resume-shadow-gone` (from `Runner`) | The row's swap has not committed (any phase from `copying` to a `cutover` whose swap rolled back) and it records a shadow under which no relation stands; `ErrShadowNotFound` is reachable through the refusal, and nothing was written | Run the statement again with a restart (`--restart`, `RunOptions.Restart`), which discards the row, its slot or fence, and starts over; or, to end the change without running it, `pg-sprite discard SCHEMA.TABLE` (`Runner.Discard`, [below](#discarding-without-running-the-change)), which drops the same. By hand, a row of a run that blocked writes: `Store.Delete` the row and run again; the next run builds a fresh shadow, and the source stays fenced until `DropWriteFence` or that run's swap. Live row (it names a slot): `decode.DropSlot` the row's slot, then `Store.Delete` the row, and run again; the slot retains WAL until it is dropped, and a run started while it stands fails creating its own. A live source has no fence |
| `resume-slot-foreign` | The slot of the derived name is physical or another database's; the engine may neither decode from it nor drop it | Operator action on the slot; retrying cannot succeed while it is there |
| `resume-slot-held` | The engine's own slot is held by another backend — a previous run still draining, a lost host's stream the server has not ended yet, or a tool reading it | Wait and inspect again: match a `refused` verdict whose `Cause` is `verdict.Cause(schemachange.CauseResumeSlotHeld)`, never its text, and call again with a bounded backoff, for longer than the server's `wal_sender_timeout` (60 seconds by default); a holder that never lets go is an operator action. Read `wal_sender_timeout` from the target once (`SHOW wal_sender_timeout`) to set that bound. When it is `0`, the server does not end a lost host's stream on a timer, only once the connection is found dead, which can take hours, so pick a bound of your own: the load proof's cleanup waits as if it were the 60-second default, plus 30 seconds. Only once the host that ran it is known to be gone does an operator end a holder still connected at that bound ([replication-slots.md](replication-slots.md#free-the-wal-resume-drop-the-slot-or-start-over)). From `Runner` the refusal also wraps a `*schemachange.StandingRunError` naming the shadow, slot, and row the stopped run leaves meanwhile |
| `resume-slot-backlog` (from `Runner`) | The engine's own slot is free but already holds more WAL its stream has not confirmed than the run's `SlotLagCeiling` — what a `stream-behind` stop leaves — so the catch-up's first cycle is expected to stop the resume before the stream reads through it. Read before the stream opens or the copy restarts, so no shadow row was cleared or copied and the slot confirmed nothing (a `cutover` row whose swap rolled back is first written back to `catching_up`); judged on the slot as it stands at the resume, so a resume admitted just under the ceiling can still stop `stream-behind`. The refusal wraps a `*schemachange.SlotBacklogError` (`errors.As`) carrying `Slot`, `Unconfirmed`, and `Ceiling` in bytes, beside a `*schemachange.StandingRunError` naming the shadow, slot, and row the stopped run leaves | Retry `Run` with a `SlotLagCeiling` above the backlog, `SlotBacklogError.Unconfirmed` as a floor, and room on the volume for it (`migrate.CopySwapOptions.SlotLagCeilingBytes`, `--slot-lag-ceiling SIZE`; the resume's disk check discounts the WAL the slot already holds), or start over with `RunOptions.Restart`, which drops the slot; retrying under the same ceiling cannot succeed |
| `copy-conversion-drift` (from `Runner`) | The functions, operators, types, or collations the shadow's `USING` conversion expressions name are no longer the ones the build digested ([CO-9](invariants.md#co-9--decision-reads-resolve-to-the-real-catalog)), noticed on resume or mid-run by the copy, the verification, or the catch-up. The refusal is not a data fault, so the row stays at its last save, and the refusal also wraps a `*schemachange.StandingRunError` naming the shadow, the slot and publication or the write fence, and the row the stopped run leaves | Undo the catalog change and run the same statement again, which resumes from the row; or start over with `RunOptions.Restart`, which builds the shadow against the catalog as it now is, or abandon the run with `Runner.Discard`; retrying with the catalog unchanged cannot succeed |
| `cutover-relation-replaced` (from `Reconcile`) | The source or the shadow is no longer the relation the build recorded, read before the reconcile wrote anything | Stop; the table under the names is not the one this run proved — operator action |

`Runner` also ends with errors that are not refusals but still route differently; each leaves
the row at its last save and the shadow in place, with the source fenced (quiesced target) or
the slot under the row (decoding target):

| `Run` outcome | What it means | Orchestrator action |
| --- | --- | --- |
| `*decode.SlotExistsError` (decoding target, first start) | A logical slot of the engine's derived name already exists and no row names it: a run that ended before its row landed, or a slot made by hand. The run made nothing and dropped nothing — the slot, its publication, and the absence of a row are as the run found them | Run `Store.ReapOrphanSlots` (or `pg-sprite reap` on the same database; `--dry-run` shows what it would drop), which drops the slot once nothing holds it, and then `Run` again; a slot that stays held is an operator's to inspect |
| `*checksum.DivergenceError` | The verification pass found the shadow differing from the source — under a fence nothing should have written either, and under a stream a difference the catch-up did not settle is a confirmed divergence — so the run stops rather than repair (CO-3 `DivergenceAbort`) and the row stays in `verifying` | Do not retry blindly: a retry runs the same pass over the same shadow and stops the same way. Start the run over — `Run` again with `RunOptions.Restart`, which discards the shadow, the fence or the slot, and the row under the table lock before building afresh; or by hand, `DropShadow`, `DropWriteFence` or `decode.DropSlot`, `Store.Delete`, then `Run` — a difference that recurs under a fence is a writer bypassing it (a role that owns the table and disables it) to find. A writer in `session_replication_role = replica` — a logical-replication subscription's apply worker, a bulk restore with triggers disabled — does not bypass the fence, which is enabled `ALWAYS`: it is refused by it, and a subscription that errors and retries for the run's length is that refusal, not a divergence |
| `cutover-unfenced` (quiesced target, from `Cutover`, through `Run`) | The swap, under its lock, found the engine's write fence on the source disabled, dropped, replaced by a trigger of another shape, or not enabled `ALWAYS`; nothing is swapped and the row is in `cutover` | Retry `Run`: it installs the fence again, verifies again, and swaps; a write that landed while the fence was down makes the verification pass stop on a `*checksum.DivergenceError`. Find what changed the source's triggers |
| `*checksum.UnresolvedError` (decoding target) | The live pass could not settle a chunk: the catch-up did not confirm past the read within the wait (`lagging`), or more keys than `Live.CarryKeys` (default `checksum.MaxCarryKeys`) changed between every two rereads (`hot`) — up to that many are left for the swap to compare instead; nothing was found wrong and nothing was minted, and the row stays in `verifying`. The bound is `LiveOptions.Attempts` fresh rereads of one chunk (default `checksum.DefaultSettleAttempts`), each waited on for the catch-up up to `LiveOptions.SettleWait`, and each reread judges the chunk key by key, so a chunk written somewhere between every two of its rereads still settles as long as each key holds still across one pair of reads; a key written again between every two rereads never settles and is left for the swap, so the error needs more such rows than the swap will compare, whatever the table's total write rate. `UnresolvedError.Keys` is how many keys were still changing at the last reread | Retry `Run`: the resumed row catches up again and runs a fresh pass; that many rows written faster than the pass can read them twice is a load to wait out, write less often, or give more `Attempts`. Whether a load raises this depends on the host as well as the table: the load proof's default load, 800 writes a second spread over the table, raised none in five runs at 50,000 and 100,000 rows on a laptop with `fsync=off` ([the record](copy-and-swap-design.md#evidence-key-by-key-settling-under-the-load-proofs-default-load)), which says nothing of a slower disk or a throttled sender, so handle the stop whatever the table's size |
| `cutover-carried-diverged` (decoding target) | A key the live pass left for the swap still differed between the source and the shadow under the swap lock, after the drain; the swap rolled back, the source is live, and the row is in `cutover` | Stop and report: the stream was applied to its end with no writer on either relation, so the difference is a defect in the copy or the apply. A retried `Run` returns the row to `catching_up` and verifies again; start over with `RunOptions.Restart` |
| `cutover-drain-deferred` (decoding target) | The swap's drain met a unique-key move it could not order into the shadow; the swap rolled back and the row is in `cutover` with the position the drain reopened from | Retry `Run`: `InspectSwapped` answers `ErrNotSwapped`, the row goes back to `catching_up`, and the same changes are drained again once the rows the move touched have settled |
| `*decode.SlotLagExceededError` (decoding target) | The slot's WAL crossed `CatchupOptions.SlotLagCeiling` while the capture ran; the run stopped with the slot in place under the row. `Cause` says which measure crossed; switch on the constants, with a default branch, since the set can grow, or test `Cause.RetainsWAL()` to act on both retained-WAL causes at once: `decode.SlotLagStreamBehind` (`stream-behind`) means the stream itself had more WAL unconfirmed than the ceiling — the capture fell behind the source's writes; `decode.SlotLagWALRetained` (`wal-retained`) means the stream was within the ceiling but the server kept more WAL back than it for longer than its release interval allows — either a transaction on the source holds the slot's restart position, or the cluster writes more WAL per release interval and cycle than the ceiling holds (on a busy source the server releases the slot only to the running-transactions record before the one it acts on, so the slot keeps between one and two release intervals of the cluster's WAL, the copy's own writes included, and the ceiling must hold more than a release interval and a cycle of it, with margin); `decode.SlotLagWALRetainedHardLimit` (`wal-retained-hard-limit`) means a reading found the server keeping more than three times the ceiling (`decode.RetainedWALHardMultiple`; `decode.RetainedHardLimit` gives it in bytes for a ceiling, without overflow) before that release interval had passed — a healthy slot peaks at about twice a ceiling sized with margin just before a release, so more than three times it is WAL a transaction holds back or WAL written faster than the server releases it. Three times the ceiling is the threshold a reading is judged against, not the most the slot can hold: the slot also keeps what the cluster writes in the cycle before that reading, and it keeps retaining WAL after the stop until the run resumes or is abandoned. The error carries both measures (`Unconfirmed`, `Retained`) and the ceiling. The run holds its own copy back while the stream has more than a quarter of the ceiling unconfirmed ([D12](copy-and-swap-design.md#d12--throttle-by-chunk-time-and-slot-lag)), so the copy outrunning the apply slows the copy before it ends the run `stream-behind`; the pace does not read retained WAL, so a `wal-retained` stop is unchanged by it. `CopyPaced` is how far this run's copy was held back before the stop, the same `copier.Paced` a completed run returns on `Result.CopyPaced`: a `stream-behind` stop with a positive `CopyPaced.Waits` fell behind with the copy already slowed, and the zero `Paced` means the run made no copy or its copy was never held back. `Deadlocks` (`decode.CatchupDeadlocks`) is the catch-up's run of deadlocked flushes at the stop: `Consecutive` is how many flushes in a row the server had rolled back as a deadlock victim, and `BackingOff` says the rolled-back batch was still waiting out its `CatchupOptions.DeadlockBackoff`, which holds the confirmation below it while the source keeps writing; the zero value means no deadlock was in progress. The field is set on every cause, but only a nonzero one on a cause whose `RetainsWAL` is false adds a clause to the error text: on a retained-WAL cause the stream was within the ceiling, so the deadlocks did not cross it | Route on `Cause` first, then on `Deadlocks.Consecutive > 0`: on `stream-behind` a positive count is also an `applier.ErrBatchDeadlocked` cause, since the rolled-back flushes left the shadow unchanged, so the unique-value churn must also ease, as for that error, beside the `stream-behind` remedy below: the churn easing leaves the backlog over the ceiling; on a retained-WAL cause act on the cause alone, since a retry under the same ceiling stops again. `stream-behind`: the slot keeps the `Unconfirmed` WAL over the ceiling after the stop, so a retried `Run` under the same `SlotLagCeiling` is refused as `resume-slot-backlog` before it opens the stream or restarts the copy; once the source's write rate has dropped, retry `Run` with a `SlotLagCeiling` with margin above the slot's unconfirmed WAL as `pg_replication_slots` reads it at the retry (`Unconfirmed` is a floor: the stopped slot keeps adding the cluster's writes to it) and room on the volume for that much WAL (`migrate.CopySwapOptions.SlotLagCeilingBytes` through `pkg/migrate`, `--slot-lag-ceiling SIZE` on the CLI); or drop only the slot (`decode.DropSlot`), which keeps the shadow and the row, so the next `Run` reconciles with a fresh slot instead of copying everything again; or start over with `RunOptions.Restart`, which drops the slot and the WAL it holds and is checked against the free space (`migrate.CopySwapOptions.FreeDiskBytes`, `--free-disk` on the CLI) as a fresh run. `wal-retained`: look for the transaction holding WAL back — an open write transaction (`pg_stat_activity` where `backend_xid IS NOT NULL`, oldest `xact_start` first) or a prepared one (`pg_prepared_xacts`; a read-only transaction does not hold it) — end it, then retry `Run`; if none is found, the write rate is the cause and the run needs a higher `SlotLagCeiling`, above the `Retained` the error reports (`migrate.CopySwapOptions.SlotLagCeilingBytes` through `pkg/migrate`, `--slot-lag-ceiling SIZE` on the CLI). `wal-retained-hard-limit`: look for the holding transaction first, as for `wal-retained`, and end it, then retry `Run`; if none is found, the write rate is the cause, and the run needs a higher `SlotLagCeiling` or a source that writes less. Abandoning the run (`DropShadow`, `decode.DropSlot`, `Store.Delete`) releases the WAL in either case |
| `applier.ErrBatchDeadlocked` (decoding target) | The copy and the catch-up kept writing the same unique values into the shadow, and the server rolled the catch-up's flush back to break the deadlock `CatchupOptions.DeadlockAttempts` times in a row, each retry waiting one `CatchupOptions.DeadlockBackoff` longer than the one before; the rolled-back flushes committed nothing, the confirmed position never passed their changes, and the run stopped with the slot in place under the row. The error answers `errors.Is(err, applier.ErrBatchDeadlocked)`, and `errors.As` to `*pgconn.PgError` gives the server's `deadlock_detected` (SQLSTATE `40P01`) | Retry `Run`: the stream reopens at the row's position, at or below what the catch-up confirmed, and flushes the same changes again. Deadlocks that recur run after run are a source whose writes keep moving unique values through the range the copy is filling; retry once those writes ease, or raise `RunOptions.Catchup.DeadlockAttempts`. The n-th retry waits n `DeadlockBackoff`s, so a whole run of deadlocks waits `DeadlockBackoff × DeadlockAttempts × (DeadlockAttempts − 1) / 2` in total: about 11 s at the defaults (10 attempts, 250 ms), 47 s at 20 attempts, 5 minutes at 50. The slot holds WAL for all of it, with the slot lag ceiling still judged every cycle, so raising the attempts can turn a deadlock stop into a `*decode.SlotLagExceededError` stop; that stop carries the run of deadlocks on its `Deadlocks` field — the count in a row and whether the batch was backing off — so a host can still name the deadlocks. While a cycle waits out a backoff, `Status.BackingOff` is set |
| `*executor.LingeringHolderError` (`budget-lock-exceeded`, decoding target) | Before its capture ended, a live run waited outside the lock queue for the cutover's whole retry window, and a reader or writer held the source or the shadow for all of it. No lock was requested and nothing was swapped; the row is still in `verifying` and the slot stays under it. The error names the holder's backend, table, state, transaction age, and application name | Retry `Run` once the holder has finished: the run catches up, verifies, and cuts over. A table that always has a transaction open across the wait's two reads of `pg_locks`, 200 ms apart, never passes it, so quiesce or shorten those transactions before retrying |
| `*executor.LockWaitError` (decoding target) | A cutover attempt's wait outside the lock queue ended on its own error, the caller's context ending or a read of `pg_locks` failing, before it requested the lock. That attempt did not run; earlier attempts may have run and rolled back. The error unwraps to the cause, so a cancel still matches `context.Canceled`. Its code is `cancelled-by-caller` for the caller's own stop and `lock-wait-failed` otherwise, and describes that attempt only | Handle the cause: a cancel is the caller's own stop, and a failed read is retried like any connection error, with `Run` resuming from the row |
| `ErrCutoverRolledBack` / `ErrLockRetriesExhausted` | The swap did not commit; the source is still live and the row is in `cutover`. Exhausted retries come as a `*schemachange.LockRetriesExhaustedError` (`errors.As`) whose `Attempts` is how many the swap made — `CutoverOptions.LockAttempts`, `migrate.CopySwapOptions.CutoverLockAttempts` through `pkg/migrate` — and whose `Last` is the last attempt's failure, a `*executor.LingeringHolderError` when a reader or writer held the table through it | Retry `Run`: the row is answered by `InspectSwapped`, which sends the run back through verify and gate to a fresh swap attempt |
| `ErrTableLockLost` (`shadow-lock-lost`) | The lock session dropped mid-run; whatever was in flight was cancelled with it | Retry `Run` once the database is reachable; the row says where to continue. A retry that finds another session holding the table is refused `table-lock-held` and changes nothing |
| Another session holds the table lock mid-run (`shadow-lock-held-elsewhere`, `copy-lock-held-elsewhere`) | Another engine instance took the table while this run held it, so this run yields; whatever was in flight was cancelled, the source is untouched, and the row stays at its last save. The stop takes one of two shapes, depending on which guard notices first: a `refused` verdict with that cause, class `environmental`, and a nil error, when a working transaction notices (the copy, the cutover); or a `failed` verdict coded `invariant-violation` with an error matching `dbconn.ErrInvariantViolation`, when the verifier or the checkpoint store notices. Route both the same way: `refused` with either cause, or `failed` with `errors.Is(err, dbconn.ErrInvariantViolation)` | Do not retry automatically, whatever the class says: surface it to an operator. The operator finds the holder with `dbconn.LookupTableLockHolder` or from the `*dbconn.TableLockHeldError` a rerun returns (its `Holder` names the backend, `application_name`, and connect time), and reads the row with `pg-sprite status`. Then they let the other run finish, end it, or abandon it with `pg-sprite discard`, and run the statement again. A rerun while the holder lives is refused `table-lock-held` and changes nothing. A rerun once it has ended resumes from the row if the row is still this run's; if the other holder discarded it or finished the change (the row is gone or `done`), the rerun starts the change anew, so check `pg-sprite status` first. `TestCopyAndSwapRunThatLostItsLockResumesOnceTheOtherHolderEnds` (`pkg/migrate`) walks each shape |
| An error wrapped `after the checkpoint in phase …` | The row saved; `AfterCheckpoint` returned an error after it | The row and the run are consistent; retry `Run` when the hook's cause is cleared. A hook that fails at the first save leaves the shadow, since the row records it. A hook that fails at the done save stopped nothing: `Run` returns the completed `Result` beside the error, with `Result.Checkpoint.Phase` in `PhaseDone`, and a retry would start a new change |
| `context.Canceled` / `DeadlineExceeded` | The caller stopped the run; a cancelled copy saves what its committed chunks landed before returning. A caller that cancelled with a cause of its own (`context.WithCancelCause`) gets both: the error answers `errors.Is` for the cause and for `context.Canceled` | Retry `Run`; the copy continues from the saved watermark |
| `*schemachange.CatchupWaitError` (decoding target) | The caller stopped the run while it waited for the stream to confirm past a marker — before the verification pass, or again after a resume — and the error carries what the capture was waiting on at that moment: `Marker`, `ShortOfMarker()` (the bytes the confirmed position trailed it, known even before the catch-up's first cycle), and `Status` with the confirmed position and the counts of changes the source had not yet made visible (`Invisible`), deferred behind an in-flight chunk or a batch a constraint refused (`Deferred`), or held until the stream passes a read the flush made (`Held`). `Err` is what ended the wait: the context's error, or whatever an injected `RunOptions.Sleep` returned. It still answers `errors.Is` for `context.Canceled` / `DeadlineExceeded` and for the caller's own cause, so routing is unchanged; the row keeps the phase it waited in, `catching_up`, or `verifying` for a row resumed there | One error is one snapshot: store `Status.Confirmed` from each stopped run and compare it with the next. A confirmed position that moved is a slow copy or a busy source, and `Run` again continues it; one that never moved while `Invisible` stayed above zero is a commit the source will not make visible — a writer waiting on `synchronous_standby_names` with no standby to confirm — and no retry drains it until the source does |

A refusal from either read leaves the row and the slot as they were. A `Reconcile` that fails
after its marker leaves the row in `reconciling`, and `InspectResume` answers that row as
reconcile whatever the catalog shows under the slot name, so the adapter repeats `Start`
rather than deciding anything itself. A `Reconcile` whose clear of the shadow above the
watermark cannot take its fence within the caller's `lock_timeout` — an earlier run's
transaction still writing into the shadow — returns the server's `55P03` as a
`*pgconn.PgError`, not a refusal. It fails before the marker and before any slot command, so
the row, its watermark, and the shadow are as they were, and repeating `Start` once the
writer has ended is safe.

#### What a live `Run` holds open

A `Run` on a decoding target keeps server sessions outside the pool it is handed, and draws on
the pool besides; an importer running many tables from one process sizes for both:

- **Outside the pool, dialled from the `dbconn.Config`:** the table-lock session for the whole
  run; one replication connection to create the slot on a first start, closed once the row
  naming it commits; one for the capture's stream while the row is in `copying`,
  `catching_up`, or `verifying`; and one for the drain's stream during each swap attempt,
  opened after the capture has ended — one at a time, so the two free `max_wal_senders`
  preflight requires leave one as headroom; one plain connection that
  holds the slot's advisory lock only while the run makes its slot and commits its first row
  (`Store.WithSlotLock`); and one plain connection for the drain's marker and slot reads during
  each swap attempt. None of these waits on the pool, so a claim or a swap never holds a pool
  connection while waiting for another — as many live runs at once as the pool has connections
  all finish (`TestRunnersOnOnePoolDoNotStarveEachOther` runs four on a pool of four;
  `TestSlotLockLeavesThePoolToTheCallback` runs a claim on a pool of one).
- **From the pool:** `Copier.Workers` connections (default `copier.DefaultWorkers`) while the
  copy runs, one at a time for the capture's flushes and the checkpoint saves, one for the
  verification pass, and one for the swap transaction. A pool of only the workers would
  leave the catch-up's flushes waiting behind the copy while the slot's lag grows, so no
  entry point admits one. The floor is
  `schemachange.MinPoolConns(Copier)`, which `migrate.CopySwapMinConns(Copier)` returns
  too, and the sizing rule does not depend on which entry point a host calls: `Runner.Run`
  refuses a smaller pool before it takes the table lock
  (`TestRunnerRefusesAPoolBelowTheFloorBeforeCreatingAnything`,
  `TestRunnerRefusesAPoolBelowTheFloorBeforeTakingTheTableLock`), and the front doors
  (`migrate.Run` and `migrate.RunDesired`) refuse it earlier still, before the preflight; in
  every case nothing is created and the error matches
  `errors.Is(err, executor.ErrPoolTooSmall)`. Only the front doors turn the refusal into a
  verdict (`code: pool-too-small`, with the remedy in `detail`); `Runner.Run` returns the
  wrapped sentinel alone, so an adapter on it maps the error itself, and
  `executor.OutcomeCode(err)` answers `pool-too-small` for it. The error's text carries only
  the connection counts (needed, copy workers, held), no table or connection names, so it is
  safe to render. A nil pool is refused with `schemachange.ErrInvariantViolation`. The floor
  is the workers plus two, six with the default workers: one connection beyond the workers
  keeps the flushes landing while every worker holds its connection
  (`TestRunCopySwapFlushesAtThePoolFloorWhileEveryWorkerWaits`),
  and the second is headroom so the flushes and the checkpoint saves and progress reads do
  not queue behind one another. The check also runs when a stopped
  run resumes or is restarted, so a run stopped before the pool was shrunk is refused, and
  keeps its slot or fence and its checkpoint row, until the pool is raised again. While a
  stopped live run is refused this way its slot keeps retaining WAL on the source, so a host
  alerts on the slot's lag and raises the pool promptly. The check runs before the row is
  read, so it applies whatever the row still needs: a row past its swap that has only the old
  table left to drop, and a `Restart` that only discards, are refused on a pool below the
  floor too. The floor
  is per run: a host running several copy-and-swap runs at once from one pool sizes it for
  all of them. A host that builds its pool with
  `pkg/dbconn` sizes it with `dbconn.Config.MaxConnsFloor`, which raises only the default
  size and keeps a `pool_max_conns` the URL sets. A host that opens its pool another way
  sets the pool's maximum (`pool_max_conns` on the DSN, or `pgxpool.Config.MaxConns`) to at
  least `schemachange.MinPoolConns(Copier)`: `pgxpool`'s default is the larger of 4 and the
  machine's CPU count, below the default floor of six on a machine with fewer than six CPUs,
  and every run on such a pool is refused.
- **Which pool:** build it with `dbconn.NewPool`. That pool bounds every session's
  `lock_timeout` and `statement_timeout`, proves session affinity, and drops a `pg_catalog`
  entry that `search_path` lists after a user schema, so no lookalike catalog name can answer
  the engine's reads. `checkpoint.NewStore` accepts any `*pgxpool.Pool`. On a pool built another
  way, these reads spell every relation, function, cast, and operator through `pg_catalog`, so
  they hold whatever its `search_path`: `Store.Ensure`, `Store.Load`, the reaper, the slot
  lock, `decode.MarkWAL`, `applier.ReadSnapshot`, the catch-up's position read, `Store.Save` and
  `Store.Delete` with the table lock confirmation they run first, and
  `dbconn.LookupTableLockHolder`. Such a pool also brings its own timeouts or runs without them.

### What `Runner.Run` returns

`Run` returns a `Result` only with a nil error; with an error it returns the zero `Result`, so
read no field of it then. A returned `Result` means the swap committed and the row is `done`
(`Result.Checkpoint`). What the adapter can record about the swap depends on how the run met it:

| How the run met the swap | `Swapped` | `SwapProven` | `OldTableDropped` | `Verification` | `CarriedCompare` |
| --- | --- | --- | --- | --- | --- |
| This run's cutover made it | The proof of the renames | `true` | `true`, or `false` under `KeepOld` | This run's pass | The swap's compare; zero when it compared no key |
| A resume found it committed with the retained source still there | The proof re-derived from the catalog | `true` | `true`, or `false` under `KeepOld` | Zero: no pass was made | Zero: the catalog does not record it |
| A resume found it committed with the retained source already dropped | Zero `SwapProof` | `false` | `true` | Zero: no pass was made | Zero: the catalog does not record it |

`SwapProven == false` does not mean the swap is in doubt: it committed, but the renames it
performed can no longer be read back once one side of them is gone, so there is no proof to
persist; `Shadow` still names the table that is now live. Record the swap's renames only when
`SwapProven` is true. `Reconciled` and `Reconciliation` say whether a live run replaced a lost
slot on its way there. `CopyPaced` says how far the stream's lag held this run's copy back:
how many chunk claims waited, how many of those waits ran out, and the time spent waiting. It is
the zero `copier.Paced` for a quiesced run, for a run that resumed past its copy, and for a copy
the stream kept up with. Like every field it is not returned with an error; a run the slot lag
ceiling stopped carries the same count on the `*decode.SlotLagExceededError` it returns
(`CopyPaced`), so a run that ended `stream-behind` still says whether its copy was held back.
`CarriedCompare` says what
the swap paid under its `ACCESS EXCLUSIVE` lock to compare the rows a live verification pass
could not judge because the application kept rewriting them: `Keys`, how many it read on
each side, and `Elapsed`, how long those reads ran inside the lock. That is the compare's
share of the lock, not the whole hold, which also covers the drain, the checks, the renames,
and the commit. It tells a swap that compared keys from a plain one; a key that differed
would have refused the swap as `cutover-carried-diverged`, so a returned `Result` always
found them equal. It is zero for a quiesced run, for a live pass that left no key, and for a
run that resumed past its swap. A swap whose commit the run never heard back about, and
then found committed in the catalog, keeps the compare its attempt ran. `pkg/migrate` puts
the same count and time in the verdict's `Detail`.
The compare reads at most `checksum.MaxCarryKeys` rows on each side, bounded otherwise only
by the swap's `statement_timeout`, which rolls the swap back with the source live.

### Routing the checkpoint store's own refusals

Before `Load` can be guarded on the statement's fingerprints, the resume reads the row with
`checkpoint.Store.Inspect`, guarded on the row format and the phase alone, because the row's phase and
shadow proof are what tell it which statement it is resuming. `Inspect`, `Load`, and `Save`
share a set of typed errors about the table and the row format that are about the engine
installation, not the run, and each means a different action:

| Error | What it means | Orchestrator action |
| --- | --- | --- |
| `ErrTableMissing` | The `pgsprite.pgsprite_checkpoint` table does not exist in this database; `Ensure` has never run here | Run `Store.Ensure` (the engine role needs database-level `CREATE`, or the table is [pre-provisioned](engine-role.md)) and read again |
| `ErrTableBehind` | The table exists but lacks a column this engine uses: the engine was upgraded and `Ensure` has not run since | Run `Store.Ensure`, which adds the missing columns, and read again; a retry without `Ensure` reproduces it |
| `ErrTableNewer` (`*checkpoint.TableNewerError`, `Unknown` naming the columns) | The table carries columns this engine does not know: a newer engine shaped it, or an operator added a column by hand. `Ensure` ran no DDL | Operator action — run the newer engine, roll the table back to this engine's shape, or drop the hand-added column; retrying this engine cannot succeed while the columns are there |
| `*IncompatibleError` with `Mismatch == MismatchFormat` and `Stored.FormatVersion < checkpoint.FormatVersion` | The row was written by an older engine whose row format this engine does not read | Operator action: finish or abandon the old run. When no run is in flight, `Store.Delete(Stored)` is the fresh start; the row is never silently rewritten |
| `*IncompatibleError` with `Mismatch == MismatchFormat` and `Stored.FormatVersion > checkpoint.FormatVersion` | The row was written by a newer engine | Upgrade the engine; this one must not touch the row |
| `*IncompatibleError` with `Mismatch == MismatchPhase` | The row stands in a phase this engine has no name for (`Have` is the stored name, `Want` the names this engine knows): a newer engine of the same row format wrote it, since the phase set only grows within a format | Upgrade the engine, or finish the run with the engine that started it. This engine must not touch the row: `Save` refuses it the same way, and a restart (`--restart`, `RunOptions.Restart`) cannot clear it, since the refusal comes before any discard. Abandoning the run by hand needs more than the row, and this engine cannot tell from an unknown phase whether the newer engine's swap already committed: if no relation bears the shadow's name, the swap may have committed — a retained `_old` relation says it did — and the run is the newer engine's to finish. Otherwise, with no run in flight, `DropShadow` the shadow, `decode.DropSlot` the row's slot or `DropWriteFence` a fenced source, as for `resume-shadow-gone`, and only then `Store.Delete(Stored)` |

Releases through v0.3.3 write format 2, whose model fingerprints leave out the table's
storage parameters and its columns' sequence declarations. A copy-and-swap run in flight across the upgrade to format 3 surfaces as
`MismatchFormat` with `Stored.FormatVersion == 2`: finish it with the release that started
it, or, once no run is in flight, `Store.Delete(Stored)` and start over.

Releases through v0.5.7 write format 3, whose model fingerprints leave out the columns'
compression methods and storage modes. A copy-and-swap run in flight across the upgrade to
format 4 surfaces as `MismatchFormat` with `Stored.FormatVersion == 3`, and is handled the same way.

The release that adds the shadow proof's `conversion_fingerprint` keeps the row format, but a
copy-and-swap run whose statement retypes a column with `USING` and that is in flight across
the upgrade cannot resume on the new engine: the row's proof carries no fingerprint, the
resume re-derives one, and the proofs differ, so the resume is refused as
`resume-row-mismatch`. Finish such a run with the release that started it, or abandon it with
a restart (`--restart`, `RunOptions.Restart`), which drops the shadow and copies the table
again. Runs whose statement has no `USING` conversion resume unaffected.

`ErrTableBehind` wraps the server's own `42703` undefined-column error, so an adapter that
logs the chain sees both the engine's classification and the server's words. `ErrTableNewer`
comes from `Ensure`'s read of the table's shape, before any statement could fail, so it
carries no server error; the `*TableNewerError` names the columns instead.

### Verdicts of a statement routed to copy-and-swap

The tables above are the engine's own vocabulary — `Runner.Run`'s errors and refusals — for
an adapter that drives the copy-and-swap packages directly. The imperative front door,
`migrate.Run`, folds that vocabulary into the same one-verdict contract every other route
reports through, so an adapter that already consumes `verdict.Verdict` reads a copy-and-swap
run without a second error taxonomy. A statement the router assigns to the copy-and-swap
backend ends in exactly one of four verdicts:

| Verdict | What it means | Orchestrator action |
| --- | --- | --- |
| `outcome: executed-via-copy-and-swap` | The shadow was built, filled, verified, and swapped in under the source's name; `detail` says how many rows and chunks the verification pass covered, whether the retained source was dropped or kept under its `_old` name — when kept, the name and the `DROP TABLE` that ends the rollback window — whether the run first reconciled a lost slot, and — for a run that blocked writes (`--block-writes`) — that the source's writes were fenced for the run's length, since exit 0 otherwise reads as online-safe; `writes_blocked: true` says the same for a machine, on this outcome and on a failed run whose fence went on: one whose fence the catalog shows still standing after the stop, or that was abandoned after the fence went on. A blocked-writes run that stopped before its fence went on reports `false`, since the table kept taking writes; its detail says so and that running the statement again starts from the beginning, or, for a run refused at a table lock another session holds (`table-lock-held`), that it created nothing and which holder to wait for. One refused at a table lock another session holds reports `false` whatever that session left on the table, since this run placed no fence and saved no row; its detail says so. So does a stopped run whose checkpoint row remains with no fence standing on the table — dropped and created again, or its fence dropped or disabled by hand — whose detail says the table takes writes until the run is resumed. A fence that stands with no row behind it (its row deleted by hand, or a fresh run's row that never landed) reports `true`. When the catalog read after the stop fails, the fence is reported and the read's error is joined to the run's; that joined error, matched by neither a sentinel nor a type, is the only marker of a fence reported but not confirmed, so an adapter that must tell the two apart calls `schemachange.WriteFenceStands` itself. A run whose done row is saved is this outcome even when what came after failed — `OnCheckpoint` handed the done row, or the release of the lock session; the detail then names that error. `swap_lsn` is the server's WAL position, as `pg_lsn` text, read inside the swap transaction under its lock right before it committed: a write to the table that committed below it is in the retained source and was carried over, and writes after it exist only in the new table. It is absent when the run did not hear its own swap commit — a run resumed after the swap, or one that learned of the commit from the catalog after losing its connection. `verification` carries the verification pass's figures — `rows`, `chunks`, `settled`, `unsettled`, and `carried` (`detail` states only the first three), the number of keys the live pass left for the swap to compare under its lock (a count, never the keys), every figure present, zero included — so an adapter records them without parsing prose; it is absent when the pass compared no chunk: a run resumed after its swap, or an empty table, and from a pg-sprite build older than the object, so an adapter that must tell those apart records the binary's version beside the verdict. `retained_table` is the kept retained source's name, schema-qualified with every identifier quoted, as `DROP TABLE` takes it (for example `"public"."_pgsprite_c74da4a21f58f903_old"`) — a quoted SQL identifier pair, not the plain `schema.name` form of `table`, so an adapter that binds or looks the name up unquotes it first, or derives it from `table` the way `schemachange.OldName` does —, so an adapter can end the rollback window without parsing `detail`; it is absent when the run dropped the retained source. On this outcome a non-zero `unsettled` or `carried` is a record, not a warning: the swap compared those keys under its lock and would have refused had any differed. `statistics_refresh` reports the `ANALYZE` the run made of the shadow before the swap, so the swapped-in table has planner statistics the moment it commits, in the same shape as the native type change's refresh: `columns` the statement retyped (an empty list when none), `refreshed`, and `pending`, the `ANALYZE` still to run, when it could not run within its budgets, which stops neither the run nor the swap, to be run as the table's owner; a run that only finished an earlier run's swap reports `pending` when the swapped-in table has never been analyzed and leaves the field out otherwise, so an absent `statistics_refresh` says nothing about the table's statistics, and `statistics_refresh`, not the end of `detail`, is the stable way to read it. The error is nil | Done. Exit 0 at the CLI; the outcome token is distinct from `executed-natively` so an adapter can tell the two paths apart in its record |
| `outcome: refused`, `reason: backend-unavailable` | The plan routes an operation to copy-and-swap that the engine does not carry yet; nothing executed. With `cause: add-column-probe-locked` (`class: environmental`), every operation routed there is an `ADD COLUMN` whose catalog-only proof met another session's lock, from `migrate.Run` and `migrate.RunDesired` alike; a desired plan carries the cause only when every statement it refuses is such an add, since a retry would meet any other refusal again. The error is nil | With the cause, plan and run the same statement or file again once the lock is released, with a bounded backoff; without it, planning again refuses the same way, so route it to the operator |
| `outcome: refused`, `reason: copy-and-swap-refused` | The route's own gates declined: the run did not open the route (`cause: copy-and-swap-not-enabled`, `class: capability-boundary` — the route is in preview and runs only when `CopySwap.Enabled` is set; raised before the route's preflight runs or anything is written, after target resolution and planning have read the catalog; `cause: partitioned-index-rebuild`, also `class: capability-boundary`, in its place when every operation routed there retypes a column a partitioned parent's partitioned index reads, which the opened route would refuse as a partitioned parent, so enabling the route does not run it; the cause is read from the planner's in-process decisions, so a `plan.Report` decoded from JSON and handed to `AdmitPlanCopySwapRoute` gets `copy-and-swap-not-enabled` for the same change), the preflight found a table shape or an environment it will not run against, or a shadow operation refused mid-run to keep an invariant. `cause` is the route's token unchanged — a `copy-and-swap-…` cause from the gate or the preflight, a `shadow-…`, `cutover-…`, `resume-…`, or `copy-…` cause from the shadow operations — and `class` is its routing class. A `migrate.Run` shape refusal also carries `causes`, every shape cause the table has with its own `class`, `detail`, and `next_step`, the verdict's `cause` first. `cause` and `class` are the verdict's routing authority; `causes` is for showing each cause, and a shape refusal's class is environmental only when its replica identity is its one cause. A `migrate.Run` live run follows them with the environment causes a read-only preview finds without the shape proof (logical decoding, a slot collision, slot or WAL sender headroom), each with `advisory: true`, which decided nothing: the environment check runs once the shape passes. A consumer that loops over `causes` skips the advisory ones or shows them as a heads-up, not as more reasons the table is refused. A `migrate.RunDesired` result refused for the table's shape carries the same list on `DesiredResult.Causes` (`causes` in the JSON), whether the plan was refused whole at admission or a statement was refused at its own preflight during execution, where its entry of `Verdicts` carries the list too; the field is absent on every other result. Desired-state execution always runs live, so the list carries the same advisory causes after the shape causes, in a plan refused whole at admission (and its dry run, `migrate.AdmitPlanCopySwapPreflight`) as at execution. Branch on the typed `cause` and `causes`, not on `detail`, whose text a release may extend. The error is nil | Route on `cause` with the two tables above and [refusal-classes.md](refusal-classes.md#copy-and-swap-refused-keyed-on-copyswaprefusalcause). The not-enabled refusal and a preflight refusal touched nothing. `partitioned-index-rebuild` touched nothing either; route it to the operator rather than retry with `CopySwap.Enabled`: the change runs once the partitioned index is dropped in a run of its own, and the index is recreated after the retype ([limitations](limitations.md)). A refusal raised after the row was saved — a `cutover-…` or `resume-…` cause — leaves the row, the shadow, and the run's hold on the source in place: the write fence of a run that blocked writes, or the replication slot of a live run, which pins WAL until it is dropped; the cause says whether the next run clears it or the run is abandoned first. When the refusal names what the run leaves, the verdict carries it typed as `standing_run`, which the paragraph after this table describes. A `migrate.Run` verdict refused `copy-and-swap-pk-unsupported` for a table with no primary key carries `guidance` `add-integer-primary-key`, the online key addition after which the change runs again and meets the table's other shape checks; render it beside `cause` and `detail`. `migrate.RunDesired` carries the same cause and class and no `guidance`. A missing privilege is not this reason: it is the same `insufficient-privileges` refusal the native route reports, with the exact `GRANT` in `detail` |
| `outcome: failed`, with `code` | The run stopped on an error that is not a refusal; the error is returned alongside the verdict. `code` is `cancelled-by-caller` when the caller's context ended — whatever cause the caller cancelled it with: the code says only that the context ended, so an adapter that cancels with reasons of its own (a lost lease, a failed health gate) tells them apart with `errors.Is(err, <its cause>)` on the returned error, `invariant-violation` when the engine caught a breach of its own contract, `data-fault` when the server rejected the rows as the statement would shape them — a `*pgconn.PgError` in SQLSTATE class `22` or `23` that names no `pg_catalog` relation: a value the new type will not hold, a constraint the copied rows break — `pool-too-small` when the pool holds fewer than `migrate.CopySwapMinConns(Copier)` connections — refused before the preflight with nothing created, the error matching `errors.Is(err, executor.ErrPoolTooSmall)`; resize the pool rather than retry — `table-lock-unconfirmed` when the table lock session runs as a role that cannot read when its own session started (the connection logs in as one role and runs as another, through the `role` connection parameter or `SET ROLE`) — refused before the lock is taken with nothing created or saved, the error matching `errors.Is(err, dbconn.ErrSessionStartHidden)`; a pool whose sessions switch role the same way is refused with the same code and error before the preflight, since the swap runs on the pool and identifies its own session by its start; it is permanent, so connect as the role directly, or grant it `pg_read_all_stats`, which also lets it read every session's query text and statistics across the cluster, rather than retry — `table-lock-held` when another session holds the table's lock (a run in progress, a discard, a partitioned build, or a row security change on the table) — refused at once, after the preflight and before the lock is taken, with nothing created or saved, the error matching `*dbconn.TableLockHeldError` naming the holder; it is not permanent, so retry once the holder has ended; a working transaction that sees the lock held by another backend after the run took its own is `invariant-violation`, never this code, and its error carries a `*dbconn.TableLockHeldElsewhereError` naming that backend, which matches `dbconn.ErrInvariantViolation` and is not a `*dbconn.TableLockHeldError`; a caller's context that ends while the refusal reads the holder makes the same error `cancelled-by-caller` here, while `executor.OutcomeCode`, which the row security and partitioned verdicts use, reports it as `table-lock-held`, so an adapter that retries on the code checks `errors.Is(err, context.Canceled)` first — `slot-lag-exceeded` when a live run's slot crossed its lag ceiling (a `*decode.SlotLagExceededError`), with `cause` naming the measure that crossed it, the same token as the error's `Cause`: `stream-behind`, `wal-retained`, or `wal-retained-hard-limit`, and with `slot_lag` (`Verdict.SlotLag`) carrying the error's figures — `slot`, `retained_bytes`, `unconfirmed_bytes`, `ceiling_bytes` — with `suggested_ceiling_bytes`, the ceiling to resume under (twice the retained WAL, never below twice the ceiling, rounded up to a power of two and held at 2^62, so store it as a signed 64-bit integer), and `resumable`, which is `true` on every slot lag stop today since the stop always keeps the checkpoint row and the slot — `budget-lock-exceeded` when a reader or writer held the table through every cutover attempt's wait outside the lock queue, for the run's whole lock budget (`CutoverLockAttempts` and `LockTimeout`), so the swap never requested its lock and nothing was swapped: the error carries the `*executor.LingeringHolderError` naming the holder, inside a `*schemachange.LockRetriesExhaustedError` once the swap's attempts ran out, whose `Attempts` the verdict's `attempts` carries (absent on a live run that stopped in its wait before the cutover, which made no attempt; only a live run waits there, so a `--block-writes` run stopped at the cutover always spent its attempts, and an `attempts` absent from its verdict means a binary that predates the field), and `lock_holder` names that session: `pid`, `table`, `held_ns`, and, when the connected role can see the session, `state`, `application_name`, `transaction_age_ns`, and `query_age_ns`; it is `budget-lock-exceeded` too when the swap's attempts ran out with the last one's lock request cancelled by the server's lock timeout (`Last` is the `*pgconn.PgError` with `Code` `55P03`, `attempts` carried the same way, no `lock_holder`), and when a step outside the cutover — the shadow build, the write fence, a copy, verification, or flush transaction, the old-table drop, a checkpoint row save — waited out its `lock_timeout` (the server's `55P03` in the returned error, no `attempts`), the code a native step's lock wait reports — and `execution-failed` for everything else — a divergence, an unsettled chunk, a rolled-back swap, a lost lock session, lock retries whose last attempt the server cancelled as a deadlock victim (SQLSTATE `40P01`, as a native step's deadlock is; these carry `attempts` too; a verdict whose code outranks the spent cutover, such as `slot-lag-exceeded`, does not), a statement timeout (`57014`). A consumer that meets a `code` it does not know treats the stop as one an operator reads by hand. The cancellation, the breach, the data fault, and a divergence each outrank a slot lag stop the same error carries alongside; `cause` is set only under `slot-lag-exceeded`. `slot-lag-exceeded` is not permanent, yet a `stream-behind` stop is refused at its resume (`resume-slot-backlog`) until the ceiling is raised, so route its retry on `cause` ([execution-model](execution-model.md#outcome-codes)) | `detail` says what the stop left and what to do with it. A data fault would stop the same way on every resume, so the Runner abandons the run itself before returning (`*schemachange.AbandonedError`): the shadow is dropped, the fence is taken off the source or the slot is dropped, and the checkpoint row is deleted — nothing is held; the verdict says so with `abandoned: true`; correct the data or the statement, then run it again without any acknowledgement, and the run starts from the beginning. Every other stop leaves the checkpoint row at its last save with the run's hold on the source — the fence or the slot: a divergence (`*checksum.DivergenceError`) is wedged in `verifying`, and a data fault whose abandon itself failed (the same `code: data-fault` with `abandoned` unset; the detail says the run "could not be abandoned") is held the same way (a `data-fault` that carries `failed_step` or `forced: true` is a native step, not a copy-and-swap run, and has nothing to restart: route every `data-fault` by the list under "When to start over rather than resume" in [stopping, resuming, and starting over](#stopping-resuming-and-starting-over)); for both the detail says to correct the data or the statement and then start the run over with the restart acknowledgement (`--restart SCHEMA.TABLE`; `CopySwapOptions.Restart`), which drops the shadow, takes the fence off the source or drops the slot, deletes the row, and runs the change from the start, or to abandon the run with `pg-sprite discard SCHEMA.TABLE` (`Runner.Discard`), which drops the same things and does not run the change. A `stream-behind` slot lag stop names the same discard beside raising the ceiling. A run refused under `table-lock-held` says that it created and changed nothing and names the holder's backend to wait for. Any other stop says that running the same statement again resumes from the row. The detail is written for the CLI operator and names CLI flags (`--restart SCHEMA.TABLE`, `--slot-lag-ceiling SIZE`), so an adapter that shows its own users a remedy builds it from the returned error, such as `*decode.SlotLagExceededError` and its `Cause`, rather than relaying `detail`; a wrapper of the CLI's `--json`, which has no error to match, routes a slot lag stop on `code: slot-lag-exceeded` and its `cause`, and resumes it under `slot_lag.suggested_ceiling_bytes`. A slot lag stop's `detail` is several lines, the first saying what stopped the run; a host that renders verdicts as text lines the later lines up under the label with `verdict.IndentDetail`, as the CLI does, and a host that shows one line takes the first. The `Run` outcome table above is the finer map. Match the wrapped error with `errors.Is`/`errors.As` for the finer routing — the verdict's `code` is the coarse class |

A `copy-and-swap-refused` verdict whose refusal stopped a run, or refused its resume, with
its checkpoint row standing names what that run leaves in `standing_run`, the typed twin of
the leftovers `detail` names, so a wrapper of `--json` can warn that the run recorded a
replication slot, which retains WAL until it is dropped, or a write fence, without parsing
prose. The field is what the checkpoint row records, not a catalog reading: whether the fence
still stands is `writes_blocked`, and a slot or publication dropped by hand is still named.
Every verdict whose
cause is `cutover-schema-drift`, `cutover-fidelity-drift`, `copy-conversion-drift`,
`resume-source-changed`, `resume-slot-held`, or `resume-slot-backlog` carries it, and so does
a `resume-row-mismatch` whose row describes the shadow under the derived name: exactly the
refusals that wrap a `*schemachange.StandingRunError`. A `migrate.Run` host, whose refused
verdict comes with a nil error, reads `Verdict.StandingRun`; a `schemachange.Runner` host reads
the same facts with `errors.As` on the returned error. Its keys are `shadow`, the shadow table schema-qualified with every
identifier quoted, as `DROP TABLE` takes it; `hold`, `slot` for a live run's replication slot
and publication or `write-fence` for the fence of a run that blocked writes; `slot`, the
slot's name as `pg_replication_slots` shows it, and `publication`, quoted as `DROP
PUBLICATION` takes it, both present only under `hold: slot`; and `phase`, the checkpoint row's
phase, spelled as `pg-sprite discard --json` spells its `row_phase` (for example `verifying`).
Matched against the report of the `pg-sprite discard` that follows, `slot` and `phase` read the
same as its `slot` and `row_phase`; `shadow` and `publication` are quoted here and bare there,
the shadow schema-qualified here and in the table's schema there, so a wrapper that pairs the
two unquotes them first. The `cause` says whether the run can
resume once it is acted on or must be started over (`--restart SCHEMA.TABLE`) or discarded
(`pg-sprite discard SCHEMA.TABLE`), which drop all of it. `standing_run` is absent on every
other verdict, including a `resume-row-mismatch` whose row is not this table's run, a
`resume-slot-foreign` slot, and `resume-shadow-gone`, whose shadow is gone though its row and
hold still stand, so read that refusal by its cause. The verdict has no format version of its
own: a pg-sprite build older than the field never writes it, so an adapter that must tell "no
run stands" from "not reported" records the binary's version beside the verdict.

A `partitioned-index-rebuild` refusal names, in `partitioned_indexes`, every partitioned index
that reads the retyped column, in name order, so an adapter can tell the operator which
index stands in the way, without parsing `detail`. Each entry has `name`, the index
schema-qualified with every identifier quoted; `kind`, `plain` for a standalone index that
enforces nothing, `unique` for a standalone unique index, or `constraint` for the index a
primary key, unique, or exclusion constraint is backed by; and `constraint`, that
constraint's name, quoted, present only under `kind: constraint`. `migrate.Run` runs a
statement that only retypes columns online when every entry would be `plain` or `unique`: it
builds a copy of each partition's index concurrently, then retypes the column and attaches
the copies in one brief transaction, and needs `Options.Connection` to open the build
sessions. `migrate.RunDesired` runs a planned statement of that shape the same way, which its
plan marks with execution `partitioned-retype`, and stops before any statement runs when
`Options.Connection` is unset, and refuses the whole plan with this cause before any statement
runs when a partition's index has a shape the copy cannot carry
(`migrate.AdmitPlanPartitionedRetypes`, which `migrate --desired --dry-run` calls too). So a refusal whose entries are all `plain` or `unique` came
from a statement that does more than retype, a resumed or forced run, or a partition's
index whose shape the copy cannot carry; one with a `constraint` entry offers only the
locked `--force` run, or a change that keeps the values unique throughout, since PostgreSQL
ties a constraint's index to its constraint.
`migrate.Run` sets `Verdict.PartitionedIndexes`; `migrate.RunDesired` and
`AdmitPlanCopySwapRoute` set `DesiredResult.PartitionedIndexes` (`partitioned_indexes` in its
JSON) over every statement the plan routes there. The indexes ride on the planner's
in-process decisions, as the cause does, so a `plan.Report` decoded from JSON gets neither.
The field is absent on every other verdict and result, and, like `standing_run`, a build
older than the field never writes it.

The online retype has two outcome codes of its own for a run that stops. A partition's index
shape the copy cannot carry is the executor's `partitioned-retype-index-shape`, which is
permanent; `migrate.Run` returns it as the `partitioned-index-rebuild` refusal above, with a
nil error, and rerunning gives the same refusal until the index changes.
`partitioned-retype-tree-changed` is a failed verdict with that code and the wrapped
`executor.ErrRetypeTreeChanged`: the tree or its partitioned indexes changed while the copies
were built, the copies stay, and it is not permanent, since a rerun of the same statement
keeps them and copies what changed. The copies' names, and how an operator drops them, are in
[When the online partitioned retype stops](limitations.md#when-the-online-partitioned-retype-stops).

When the online partitioned retype stops, or its swap refuses an index that changed while the
copies were built, with index copies standing on the partitions, its failed or refused verdict
names them in `retype_index_copies` (`Verdict.RetypeIndexCopies`), each schema-qualified with
every identifier quoted, read back from the catalog, and the detail gives each one's
`DROP INDEX CONCURRENTLY`. The engine never drops them: a rerun of the same statement reuses
them, so an adapter that abandons the change, with no run on the table in progress, drops each
named copy to stop paying its disk and write cost ([leftover index
copies](limitations.md#leftover-index-copies)). The field is absent when no copy stands and on
a failed verdict whose swap `COMMIT` has an unknown outcome, which may have attached them.

The adapter supplies the route's policy on `migrate.Options.CopySwap`: `Enabled`, which opens
the route for the run (the route is in preview; the zero value keeps it closed, so an adapter
that has not decided to run copy-and-swap gets the `copy-and-swap-not-enabled` refusal for
every statement the router assigns to the backend, and every native statement runs as
before); the connection the pool was dialed with (the route opens dedicated sessions — the table lock, the copy workers,
the replication stream — so the pool alone does not suffice; a statement that routes to
copy-and-swap with the connection unset is a caller wiring error: `Run` returns
`migrate.ErrCopySwapConnectionRequired` with no verdict, before the preflight, so match it with
`errors.Is` and fix the wiring rather than routing it as an outcome; the connection must also
reach the pool's database, because the table lock is an advisory lock taken on a session
opened from it, and an advisory lock excludes only runs in the database it was taken in. A
connection that is set but reaches another database than the pool — another database of the
cluster, or a database of the same name on another cluster — is the other wiring error,
`*migrate.CopySwapConnectionMismatchError`, returned the same way after the route has compared
both sides' `pg_control_system()` system identifier and `current_database()`, so the run stops
before it takes its lock or writes its checkpoint row. Match it with `errors.As` and do not
retry it: like `ErrCopySwapConnectionRequired` it is an error with no verdict, and no retry
corrects the wiring. Its message names both databases and both clusters' system identifiers,
a stable fingerprint of each server, so an adapter that posts results to a shared surface
logs the typed fields and shows a fixed line. The comparison cannot tell a cluster from a
physical copy of it — a standby, or a server restored from a base backup or a snapshot keeps
the source's system identifier — and a run wired across such a pair stops later instead, as
the environmental `shadow-lock-unconfirmed` refusal, when its first working transaction
finds no lock to confirm. A host that calls `schemachange.Runner` directly skips this
comparison, so a lock connection and a pool on different databases end the same way:
`shadow-lock-unconfirmed` on the first working transaction, before anything is written.
Although the class is `environmental`, re-acquiring the lock does not help there — every
attempt confirms from the wrong database — so escalate it as a wiring error. The check reads
`pg_control_system()`, which PostgreSQL grants to `PUBLIC`; a server that withholds it stops the route with an ordinary error), the free space on the table's
volume for the preflight's disk-headroom check, whether to keep the retained source under
its `_old` name, and whether the run blocks the table's writes — offline mode, the fenced path
(a quiesced target, in the engine's terms) that needs no logical decoding but refuses every
write to the table with `55006` until the swap — or is live. `BlockWrites` is a typed acknowledgement, not a switch: it must name the resolved target
as `SCHEMA.TABLE`, the same way `Restart` does, or `Run` returns an error before anything
executes, and an acknowledged run records a warn-level audit naming the table before the
fence goes on. `RunDesired` rejects both `BlockWrites` and `Restart`, as it rejects every
acknowledgement ([below](#rundesired-takes-no-acknowledgement)). A stopped desired-plan copy is
resumed by running the plan again, or started over by running the stopped statement through
`Run` with `CopySwap.Restart`. An adapter that builds one `Options` for both front doors passes
`RunDesired` `opts.WithoutAcknowledgements()`, which clears both, and reads which ones it
set aside from `opts.Acknowledgements()` ([below](#rundesired-takes-no-acknowledgement)). Three further
fields let the adapter size and watch the run:
`Copier` (`copier.Options`) sizes the copy — workers, chunk sizes, the chunk time they are
throttled toward — with zero values taking the copier's defaults, and its `Pace` left zero, since a
live run paces its copy by its own stream's lag and refuses a caller's; `CheckpointInterval` is how often
a copy in progress saves its landed watermark, beside the one save it makes as soon as it first lands
past where the run began (zero takes the Runner's default); and `OnCheckpoint` is
the run's phase signal. A `Copier` value the copier would refuse and a negative interval are
wiring errors refused before the preflight, like the missing connection: an error with no
verdict, matched with `errors.Is(err, schemachange.ErrInvalidOptions)` (a refused `Copier`
value also matches `copier.ErrInvalidOptions` or `copier.ErrInvalidChunkerOptions`). The native route's budget, retry policy, and size ceiling do not govern
this route: the Runner's sessions carry `pkg/dbconn`'s bounded `lock_timeout` and
`statement_timeout`, the cutover runs its own bounded lock retry, budgeted by
`CutoverLockAttempts` (1 to `schemachange.MaxLockAttempts`; zero takes five) and
`LockTimeout` (each attempt's wait outside the lock queue and in it, and every other step's lock wait;
zero takes 3 s, and a value must be shorter than 15 s, half the steps' 30 s `statement_timeout`, since
the swap waits for the source's lock and the shadow's in one statement) — a reader that holds the table
through the cutover stops the run, `code: budget-lock-exceeded`, after about the attempts times
the lock timeout plus the backoffs between them, 20 s at the defaults, and so does a cutover whose
last attempt's lock request waited out `LockTimeout` behind a holder the wait does not wait for,
such as a `VACUUM`, with the server's `55P03` as the `LockRetriesExhaustedError`'s `Last`; both
carry the attempts in `attempts`. `LockTimeout` is also the
`lock_timeout` of every other step that locks the table, its shadow, or the retained source (the
shadow build, the write fence, each copy, verification, and flush transaction, and the old-table
drop; a nonzero `Copier.LockTimeout` keeps the copy chunks), and such a step that waits it out
stops the run `code: budget-lock-exceeded`, the code a native step's lock wait reports, with the
server's `55P03` in the returned error, no `attempts`, and any checkpoint row it saved kept for a
resume. A step the
server cancels as a deadlock victim (`40P01`), the cutover's last attempt included, is
`code: execution-failed`, as a native step's deadlock is. The statements that run on the adapter's
pool rather than in a step (the preflight reads, the checkpoint table and row, the run's advisory
locks, and `CREATE PUBLICATION`) take the pool's session `lock_timeout` (a save of the checkpoint
row that waits it out stops the run `code: budget-lock-exceeded` too), so an adapter builds its
pool with the same value, as the CLI does from the same flag. The CLI wires the native
`--lock-timeout` into `LockTimeout`, so an adapter that shares one lock budget across
routes passes it to both, and a value the route would refuse fails an opened route's call before
any database work, whatever the statement routes to, with no verdict and a plain error like the
other `Options` checks, not one matching `schemachange.ErrInvalidOptions`. A direct caller of
`schemachange.Cutover` or the Runner is held to the same relation between its own
`Options.LockTimeout` and `Options.StatementTimeout`, refused with `ErrInvalidOptions` before
the first attempt. The budget is not checkpointed, so a resume may pass another.
The size ceiling guards
the native route's blind bounded attempt, which this route never makes. A statement routed to copy-and-swap and run with `--force`
does not take this route at all: `--force` keeps its one meaning, the submitted form run
natively as a bounded blind attempt, and the audit record says so.

Progress comes from one `*progress.Tracker` the adapter builds per call and hands to the
front door as `Options.Progress`, then polls with `Tracker.Progress` from its own goroutine
while `Run` or `RunDesired` blocks; the front door calls `Start` and `Finish`, so the adapter
calls neither. The steps are the statements the call runs — one for `Run`, one per planned
statement for `RunDesired` — and the detail is what executes inside the current one: a safer
sequence's statements in turn, a concurrent index build with the server's build counters, and
for a copy-and-swap the `copy`, a live run's `catch-up`, and the `checksum` pass, each with its
engine-measured counters ([the contract](progress-report.md#obtaining-progress)). The tracker
ends `finished` only for an executed outcome; a refusal or a failure ends it `failed`. Rows
copied come from the tracker, not from the `OnCheckpoint` hook, whose rows carry a key
position: the table-wide `Watermark`, or, for a run that copies a partition tree, each
partition's frontier in `PartitionProgress` beside a zero `Watermark`. `Options.Progress` replaces `Copier.Tracker`, and a policy that sets both is an
error before anything runs: a tracker reads one work source at a time, and the front door
hands it the one the phase in progress owns. A tracker serves one call at a time.
`rows_copied` counts this run's rows, rising monotonically, and
`rows_total` is the source's catalog estimate at the copy's start — `0` for a table `ANALYZE`
has never visited, and possibly below `rows_copied` once the table has grown or on a resumed
run — so a display treats `0` as unknown and a ratio over one as possible. The verdict's
`detail` reports the rows the verification pass covered once the run ends.

`OnCheckpoint` is called after every successful save of the checkpoint row with the row as
written: `UpdatedAt` is zero (use the adapter's own clock for a save time), the
`ShadowProof` bytes and the `PartitionProgress` slice are shared with the run (treat a
retained row as read-only), and the
slot name, publication name, and applied LSN are PostgreSQL's, to be mapped into generic
metadata before the row reaches an engine-neutral record. A live run that reconciles a lost
slot writes its `reconciling` marker and the resumed row straight to the store, and the hook
sees only the row the reconcile leaves. The hook runs on the run's goroutines and holds the
run up while it runs — on the goroutine that called `Run` for the phase saves, with the
table's lock session held and, for a run that blocks writes, the source fenced, and on the copy's
saving goroutine for the periodic watermark saves, where a slow call delays the next save —
so it must be safe to call from either and should return promptly. An error the hook returns
stops the run at that save as a `failed` verdict with the `after the checkpoint in phase …`
error of the `Run` outcome table above and the row as that save left it; the next `Run` over
the same statement resumes from the row. The done save is the exception: the swap has
committed and the row is done, so the verdict is `executed-via-copy-and-swap` with the hook's
error named in `detail` and a nil error, and running the statement again would start a new
change.

Divergence policy is not a knob on this seam: the front door runs the verification pass under
`DivergenceAbort` (CO-3), and a divergence is a `failed` verdict whose remedy is the
`Run`-outcome table's — start the run over — never an in-place repair. Stopping a run from
another process is likewise not a verb here: a run stops when its context ends, and the next
`migrate.Run` over the same statement resumes it; starting over instead is the restart
acknowledgement, `CopySwapOptions.Restart`, described under
[stopping, resuming, and starting over](#stopping-resuming-and-starting-over).

### Outcomes of a checksum pass under the stream

In the catch-up stage the checksum runs with `checksum.Verifier.CheckLive` while the source
is written and `applier.Catchup` applies the stream, under the policy its setting names
(`abort` or `repair`; `recopy` is refused). A caller that runs `CheckLive` under `repair`
hands the catch-up as both the `ConfirmedSource` and the `FlushGate` that holds its flushes
off the shadow while a repair recopies (`LiveOptions.Flushes`, required under `repair` and
unused under `abort`); `schemachange.Runner` runs the pass under `DivergenceAbort` and hands
only the `ConfirmedSource`, refusing a caller-supplied `Live.Confirmed` or `Live.Flushes`; it lets the pass leave up to `checksum.MaxCarryKeys` keys for its swap unless `Live.CarryKeys` names a smaller bound. Zero there means `MaxCarryKeys`, the opposite of zero on `LiveOptions` itself, and a Runner cannot be asked to leave none: a busy table that used to stop with `*UnresolvedError` (`hot`) now goes on to the swap, which may refuse it with `cutover-carried-diverged` instead, so route that refusal to a person, not to a retry. A pass returns one of six outcomes, each a typed error or a proof, and
each asks for a different action. Whether the pass wrote the shadow is part of the outcome:

| Outcome | What it means | Orchestrator action | Shadow written? |
| --- | --- | --- | --- |
| `Outcome` with `VerifiedShadow` minted (`Live()` true) | Every chunk was equal or settled against the catch-up's confirmed position; the shadow equals the source as of those positions and every change since is in the stream | Hand the proof to `GateCutover`; `Cutover` requires a `DrainFunc` that applies the stream through the final position under the swap lock, and refuses the proof without one (`cutover-undrained`) | No |
| `Outcome` with `VerifiedShadow` minted and `Carried()` naming keys (only when the caller set `LiveOptions.CarryKeys`) | Every key was equal or settled except the named ones, which changed between every two rereads; no divergence was confirmed and no chunk was lagging. The proof says nothing about the named keys, and no `CleanWatermark` is minted | Hand the proof to `GateCutover` and `Cutover` as above. Under the swap lock, after the drain, `Cutover` reads each named key on both sides and swaps only if all are equal; one that differs is `cutover-carried-diverged` with the swap rolled back. A caller that runs its own swap transaction calls `checksum.CompareCarried` there. `schemachange.Runner` sets `CarryKeys` itself | No |
| `*UnresolvedError`, no repairs | A chunk could not be settled: the catch-up did not confirm past the read within the wait (`lagging`), or some key of the chunk changed between every two rereads (`hot`, with `Keys` the number still changing at the last one and `HotKeys` the lowest few of them, so one row written over and over reads apart from churn across the chunk; both describe the chunk the error names, the first that did not settle, and `HotKeys` is diagnostic only: it feeds no decision, and its values are row identifiers, so a host that shows the message beyond its operators shows `Cause`, `Rereads` and `Keys` and keeps `HotKeys` for its logs) and the pass may not leave it for the swap: `CarryKeys` is zero, or more keys are still changing than it allows. Not a finding about the data | Run the pass again — after the catch-up has confirmed further, or when the source is quieter; `Outcome.Report.Unsettled` counts the chunks that did not settle | No |
| `*DivergenceError` (policy `abort`) | At least one chunk held still on both sides across a confirmed position and still differed; the stream delivered everything and the shadow does not match. `Report.Unsettled` may also be non-zero | Stop and report; a divergence under the stream is a defect in the copy/apply ordering [CO-4](invariants.md#co-4--the-copyapply-ordering-invariants) enforces, not a retry: a second pass reads the same shadow and stops the same way, so start the run over (the `*checksum.DivergenceError` row above) | No |
| `*UnresolvedError` with `Outcome.Repairs` listed (policy `repair`) | Every confirmed divergence was recopied and read back clean, but another chunk did not settle | The repairs are committed; run the pass again as above. No proof was minted (CO-2) | Yes — the listed repairs |
| `*RepairError` (policy `repair`) | A repaired chunk was a confirmed divergence again after its recopy | Stop and report; the recopy committed and is listed in `Outcome.Repairs`, and something other than the stream is writing the shadow | Yes — the listed repairs |

A pass that returns a context error, `ErrTableLockLost`, or `ErrPassRunning` decided nothing
about the data and wrote nothing beyond any repairs it lists. Progress during a pass is the
tracker's: `chunks_mismatched` counts the chunks the sweep found differing, which under the
stream are chunks being re-checked rather than confirmed divergences, `chunks_reread`
every settling reread, and `settle_rows_read` the rows the settling read, the sweep's row-by-row
read of each differing chunk included; the pass's final figures are the `Report` it returns.

## Invalid-index outcomes of a concurrent index build

`BuildIndexConcurrently` never drops an index. When an invalid index occupies the requested
name — or the target table carries debris a previous recovery quarantined under
`pgsprite_abandoned_<oid>` — the build refuses with a `*executor.InvalidIndexError` whose
`Cleanup` sentinel and outcome code say how strong the proof of abandonment is, and
`Recoverable()` says whether `executor.RebuildAbandonedIndex` (same statement, same budget,
a pool one connection larger) will remove it. The refusal is deterministic: **retrying the
build unchanged reproduces it**, so an adapter that classifies these codes as transient
operational errors retries forever. Route them ([runbook](invalid-index-recovery.md)):

| Outcome code | `Recoverable()` | Orchestrator action |
| --- | --- | --- |
| `invalid-index-own-leftover`, `invalid-index-abandoned`, `invalid-index-builder-unobservable` | yes | Run `RebuildAbandonedIndex` with the same statement (opt in explicitly — the build never does it for you); it removes the entry only after proving it abandoned under the table lock, or reports `*BudgetError` (`CauseLock`) and touches nothing when a build it cannot see holds the lock. When the apply was cancelled and must not resume — the leftover is to be removed, not rebuilt — run `DropAbandonedIndex` instead: the same statement, budget, and proof, stopping after the drop, on a pool of two connections rather than three. Cancelling either mid-drop returns at most `sessionCleanupTimeout` (5 s) after the cancel: the recovery stops its drop on the server first, so no drop of it runs on, and the error, still `cancelled-by-caller`, names the entry by its quarantine name with the `DROP INDEX CONCURRENTLY` that removes it ([runbook](invalid-index-recovery.md#the-automatic-recovery-rebuildabandonedindex-and-dropabandonedindex)) |
| `data-fault` (the build failed on the table's rows: duplicate values under a unique index, or an index expression raising on a row) | no | Never rebuild: it meets the same rows and fails the same way. Surface to an operator to correct the rows; the error's `Cleanup` still says what the build left — its own leftover (`ErrBuildLeftInvalidIndex`) occupies the name until it is dropped, by `DropAbandonedIndex` or the operator's `DROP INDEX CONCURRENTLY` ([runbook](invalid-index-recovery.md#a-build-that-failed-on-its-rows-data-fault)). A rerun before the rows are corrected and the leftover dropped is refused as `invalid-index-abandoned`, which the row above sends to a rebuild; that rebuild returns `data-fault` again, and its result is the one to act on. Routing on the typed error (`errors.As` to `*executor.InvalidIndexError`, then `Recoverable()`) needs neither code |
| `resource-exhausted` (the build ran out of a server resource or hit a configured limit: a full disk, out of memory, or a limit such as `temp_file_limit`) | no | Never rebuild before the resource is freed: it hits the same limit and leaves a new invalid index. Surface to an operator to free the resource or raise the limit, which the error's `Build` names (`errors.As` to `*pgconn.PgError`, SQLSTATE class `53`). A full disk or out of memory can come from concurrent load and clear on its own, so check the resource first. The error's `Cleanup` still says what the build left: its own leftover (`ErrBuildLeftInvalidIndex`) occupies the name until it is dropped, by `DropAbandonedIndex` or the operator's `DROP INDEX CONCURRENTLY`, and then the change runs again ([runbook](invalid-index-recovery.md#a-build-that-ran-out-of-a-resource-resource-exhausted)). Routing on the typed error (`errors.As` to `*executor.InvalidIndexError`, then `Recoverable()`) needs neither code |
| `invalid-index-build-in-flight` | no | Wait and retry later; the error names the backend PID |
| `invalid-index-other-table` | no | Not this change's index; surface to an operator |
| `invalid-index-not-droppable` | no | A partitioned table's index, an index partition, or a constraint's index — never debris; surface to an operator |
| `invalid-index-unproven` | no | Fail closed; surface to an operator with the catalog queries from the runbook |

`RebuildAbandonedIndex` and `DropAbandonedIndex` refuse with the same codes when the proof does not hold
(the table renamed or replaced, the entry changed, a builder visible), and their
`IndexRecoveryReport` carries what it dropped, what it skipped (quarantined entries the
server will not drop concurrently, left for an operator), and the recovery's whole
`Duration` against the budget the adapter sized as its lease. An adapter that enumerates
`executor.Codes()` exhaustively must map every row above; the set is the contract, and
[execution-model](execution-model.md#outcome-codes) is its canonical list. The rows are
not one retry class: `invalid-index-other-table` and `invalid-index-not-droppable` are
permanent — `Code.Permanent()` says so — while the rest wait on a recovery, a builder, or a
re-taken proof. An adapter sorting these codes into "retry" and "refuse" groups starts from
`Permanent()`, not from the family name — with one exception: the outcome-unknown codes
(`commit-outcome-unknown`, `blocking-outcome-unknown`, `row-security-outcome-unknown`) are
not permanent, yet belong in neither group. The change may have committed, so a blind retry
can replay it onto its own result or resume a sequence from a step that already ran; route
them to catalog inspection before any retry.

## Outcomes of a partitioned index build

`executor.BuildPartitionedIndex` builds one index on a partitioned table, partition by
partition, under the table's advisory lock. It stops at the first error and keeps what it
finished: every partition index already attached stays attached, and the parent's index stays
invalid until every partition has one. **Running the same statement again resumes from there**,
so "what persists" below is also what the rerun builds on. Two stops of a unique build remove
part of what it made first, because PostgreSQL copies the parent's invalid unique index onto
every partition created later as a valid unique index: a partition's rows breaking the index
(`data-fault`) and a stop by the caller or from outside (`cancelled-by-caller`,
`cancelled-externally`). After such a stop `migrate.Run`'s failed verdict carries
`partitioned_index_cancel` (`verdict.PartitionedIndexCancel`), whose `removed`, `kept`, and
`remaining` list the build's `ON ONLY` indexes, each schema-qualified with every identifier
quoted; a library caller reads the same lists on `*executor.PartitionedIndexCancelError`.
Route each outcome by its code (`executor.OutcomeCode`), never by error text:

| Outcome | Persists | Retry | Orchestrator action |
| --- | --- | --- | --- |
| `not-create-index` | nothing | no, permanent | The statement is not a `CREATE INDEX`; fix the caller, not the database |
| `unnamed-index`, `if-not-exists-unsupported`, `unqualified-table` | nothing | no, permanent | The `CREATE INDEX` does not name its index, uses `IF NOT EXISTS`, or does not schema-qualify its table. The build needs all three to prove what it creates; fix the statement in the desired file, then re-plan |
| `pool-too-small` | nothing | no, permanent | The pool cannot hold a partition's build session and the reserved verdict session at once; give the pool more connections, then rerun |
| `not-partitioned-table` | nothing | no, permanent | The target is not a partitioned table (it changed since the plan, or it was never one); re-plan so the change routes to the concurrent build instead |
| `foreign-table-partition` | nothing when the tree is first read; whatever was finished when a later pass finds it | no, permanent | A foreign table in the tree cannot carry an index, so the parent's index could never become valid. The build reads the tree again on every pass, so a foreign table attached mid-run is refused after the parent's index and some partitions' indexes have committed. Surface to an operator to detach or replace that partition, then re-plan |
| `partitioned-index-tablespace` | nothing | no, permanent | The statement has a `TABLESPACE` clause, which would reach the parent's index and not the partitions' indexes; remove the clause from the desired file (a partition's tablespace is chosen when the partition is created), then re-plan |
| `unique-index-partition-key` | nothing | no, permanent | The unique index does not contain the partition key of the parent and of every sub-partitioned partition among its plain key columns, each under the key's collation and with the equality operator of its operator class. `migrate --alter` ends in an `unsupported-statement`, `by-design` refusal; `*executor.UniqueIndexPartitionKeyError` names each table (`Schema`, `Table`), the columns its key lacks (`Missing`), and the columns it names only under another collation or equality operator (`Mismatched`); an entry can carry `Mismatched` with empty `Columns`, so a host that renders the refusal itself renders both. `Want` names the key's collation or operator class as display text, schema-qualified and unquoted; quote each part before putting it in SQL (`pg_catalog."C"`). A host learns the refusal before applying by calling `migrate.AdmitPartitionedUniqueIndex` with a pool from `pkg/dbconn`. A desired-state plan stops earlier, with the server's own error from the scratch build. Add the missing columns to the index, name each mismatched one under the key's collation and operator class, then re-plan. From an online attach of a partitioned table the index is a unique index or key of the parent and the host has no index statement to edit; the attach refuses before it gives the table anything, and `migrate.AdmitOnlineAttachCatalog` reports the same refusal before applying: tell the operator to change the parent's index in a run of its own, or the table's partitioning |
| `partition-detach-pending` | nothing when the tree is first read; whatever was finished when a later pass finds it | no, permanent | A partition's `DETACH PARTITION ... CONCURRENTLY` did not finish, and the server leaves that partition out when it attaches an index or drops a parent's column; a concurrent detach of another partition of the same table is refused too, since a table detaches one partition at a time. Surface to an operator to finish the detach with `ALTER TABLE ... DETACH PARTITION ... FINALIZE`, then rerun |
| `detach-default-partition` | nothing | no, permanent | The table has a `DEFAULT` partition, so PostgreSQL cannot detach one of its partitions concurrently. `migrate --alter` ends in an `unsupported-statement`, `by-design` refusal, in `--dry-run` too. Surface to an operator, who chooses the blocking plain detach (`--force` with `--allow-destructive`) or detaches the `DEFAULT` partition first |
| `partition-detach-interrupted` | the partition stays detach-pending: reads through the table already leave it out, and rows in its range are refused | yes | A `DETACH PARTITION ... CONCURRENTLY` committed its first transaction and then ran out of its lock or statement budget, or was cancelled, while it waited for older transactions. Rerun the same statement; the rerun finds the pending detach and finishes it with `DETACH PARTITION ... FINALIZE`. When the server finished the detach anyway, or an earlier rerun did, the rerun finds the partition a table of its own with the table's columns and ends `executed-natively` with `already_detached: true` and no `executed_sql`, running nothing. The rerun waits for older transactions under the same lock budget, so while a transaction older than that budget stays open, raise the lock budget for the rerun or tell an operator which session to end. Until then, writes routed to that partition's range fail |
| `table-lock-unconfirmed` | nothing | no, permanent | A role cannot see when the session holding the table lock started, so the build cannot confirm the lock is its own. When it is the lock session's own role, because the `dbconn.Config` logs in as one role and runs as another (`dbconn.ErrSessionStartHidden`, refused before the lock is taken), connect as that role directly, or grant it `pg_read_all_stats`, which also lets it read every session's query text and statistics across the cluster. When it is the pool's role (`executor.ErrTableLockUnconfirmed`), connect the pool as the role the `dbconn.Config` uses, or grant the pool's role `pg_read_all_stats`. Then rerun |
| `partitioned-index-name-taken` | whatever was finished | no, permanent | A relation that is not the requested index holds a name the build needs. The build never renames or drops it; an operator removes or renames the occupant, then the same statement resumes |
| `partitioned-index-unsettled` | everything finished | yes, after a wait | Partitions kept appearing faster than the build covered them. Retry the same statement; if it repeats, involve an operator to stop whatever is creating partitions |
| `invariant-violation` | whatever was finished; nothing on a table that was swapped in | no | The build refused to act on what it could not prove, and an adapter treats every case the same way: stop and surface the error to an operator, who reads its text (the error text is for the operator, not for routing; typed fields such as `partitioned_index_lock_lost` are for a host to read). The cases are: a table, partition, or index changed under the build while it ran (ST-7); a concurrent build landed on a replacement table, and its index is left in place and named, because the build cannot prove the index is its own; a partition was detached, renamed, or replaced after its index was built, and the error gives the last-known names of the index and the partition; the `dbconn.Config` and the pool reach different databases or servers, caught before any step (LK-1); the lock session dropped mid-run (LK-1), which also matches `errors.Is(err, dbconn.ErrTableLockLost)`, and the interrupted step can leave an invalid index or a commit whose outcome is unknown, which the rerun removes or reads under its own proof — the build drops nothing without the lock, and `errors.AsType[*executor.PartitionedIndexLockLostError]` yields `Leftovers`, each of the build's indexes that is still in place and invalid (the parent's, created or resumed, and an unattached sub-partitioned partition's `ON ONLY` index, the failed partition build's own invalid index) with `Drop`, the exact `DROP INDEX` or `DROP INDEX CONCURRENTLY` that removes it, and `Step`, the interrupted step's error, kept out of the error chain so it never routes the outcome, and `migrate.Run`'s verdict carries the same leftovers in `partitioned_index_lock_lost` (`verdict.PartitionedIndexLockLost`), whose `remaining` gives each one's `index` and `table`, schema-qualified with every identifier quoted, its `drop`, and `partitioned: true` for an `ON ONLY` index, whose `DROP INDEX` also drops the partition indexes attached under it (unlike the cancel and fault fields, whose `remaining` is a list of names, each entry here is an object), with `unverified: true` when the build could not read back what it left (`ReadBack`), so an entry may already be gone; or the catalog holds what the build does not recognize, such as an invalid attached partition index. The operator inspects the catalog (the parent's index and its partitions), repairs or fixes the wiring, re-plans, and reruns |
| `invalid-index-*` | the invalid index | per the [invalid-index table](#invalid-index-outcomes-of-a-concurrent-index-build) | A partition's concurrent build left an invalid index. A rerun removes a leftover it proves abandoned and builds again, so there is no separate recovery call; the codes that say no (`invalid-index-build-in-flight`, `invalid-index-other-table`, `invalid-index-not-droppable`, `invalid-index-unproven`) route as in that table |
| `data-fault` | a unique build: nothing (`unwound: true`), or the indexes `remaining` names; any other build: the parent's invalid index, the partition indexes built before the stop, and the failed partition's invalid index | with `resumable: true`, yes once the rows are corrected; with `resumable: false`, inspect the index first; never `--restart` | A partition's rows broke the index (duplicate values under a unique index, or an index expression raising on a row). `migrate.Run`'s failed verdict carries `partitioned_index_fault`: `index` and `partition` name the partition's index and the partition it sits on. A unique build removes what it made before it returns, because PostgreSQL would copy the parent's invalid index onto every partition created later as a valid unique index: `unwound: true` says nothing remains and the rerun starts from the beginning; `remaining` lists what it could not remove, and the returned error is an `*executor.PartitionedIndexUnwindError` whose `Unwind` says why (a `*executor.BudgetError`, or `executor.ErrPartitionedIndexUnwindUnproven` for an index it could not prove its own, such as one adopted from a partition). Each entry of `remaining` is the index as the catalog names it when the build returns: the removal renames the failed partition's invalid index to `pgsprite_abandoned_<oid>` before its `DROP INDEX CONCURRENTLY`, and the error gives the `DROP INDEX CONCURRENTLY` that removes it under that name. A caller's cancel that lands during the unwind does not cut it short; it caps it at `sessionCleanupTimeout` (5 s), and a drop the cap ends is cancelled on the server and awaited before the build returns, at most 10 s after the cancel, with no drop of the build left running. `resumable: true` says the rerun handles what is left itself and resumes. Correct the partition's rows, then run the same statement again. With `resumable: false` the run could not prove the failed build's index its own and names no partition: inspect it first ([runbook](invalid-index-recovery.md#a-build-that-failed-on-its-rows-data-fault)) |
| `cancelled-by-caller`, `cancelled-externally` | the partition indexes built before the stop, and the invalid index of the partition build the stop interrupted; for a unique build, the `ON ONLY` indexes `partitioned_index_cancel` lists as `kept` or `remaining` | yes | Run the same statement again. If `kept` or `remaining` is set, that unfinished unique index is copied onto every partition created meanwhile, so resume promptly, or back out with the named `DROP INDEX`, which for a `kept` index also drops the partition indexes attached under it ([a stopped unique build](partitioned-index-build-design.md#a-stopped-unique-build)) |
| `commit-outcome-unknown` | unknown for the last step | no, inspect first | A step's `COMMIT` did not return success. Read the catalog (the parent's index and its partitions) before rerunning |
| `budget-lock-exceeded`, `budget-statement-exceeded` | whatever was finished | yes | A step's lock or statement bound ran out. Retry the same statement later; the finished partitions are not redone |
| `execution-failed` | unknown for the last step | no, inspect first | A failure outside the typed set: the statement text holds more than one statement (`statement.ErrNotOneStatement`), a step was cancelled as one side of a deadlock (SQLSTATE 40P01, for example against a concurrent `DETACH PARTITION`), or the server returned another error. Surface to an operator; a deadlock commits nothing of its step, so a rerun resumes |
| `table-lock-held` | nothing | yes, after a wait | Another session holds the table's lock — a copy-and-swap run, a discard, another partitioned build, or a row security change on the table — so the build was refused before it took the lock; the `*dbconn.TableLockHeldError` beside it names the backend. Wait for it to end and retry |

### Outcomes of a partitioned key build

`executor.AddPartitionedKey` (and `AddPartitionedKeyAsStep`) adds an online `PRIMARY KEY` or
`UNIQUE` to a partitioned table under the table's advisory lock. It first gives every partition
its own key constraint (a concurrent unique index build, then `ADD CONSTRAINT ... USING INDEX`),
then adds the constraint of each sub-partitioned partition, deepest first, and finally the
parent's, each adopting the constraints of the partitions directly under it in one brief
transaction. `migrate --alter`
(`migrate.Run`) routes a lone named `ADD PRIMARY KEY` or `ADD UNIQUE` on a partitioned table to
it ([below](#outcomes-of-a-partitioned-key-build-1)), `migrate.RunDesired` runs a key a desired
file adds the same way, and a library caller may call it directly. It stops at the first error and keeps every partition's
finished key constraint, and **running the same statement again resumes from them**. The report
it returns with an error says what the stop left: `leaves` lists the partitions that got their
constraint (a sub-partitioned one with action `adopted`), and `changed` is true once a partition's concurrent index build began, which can
leave an index without its constraint. The codes it shares with the partitioned index build (`pool-too-small`,
`not-partitioned-table`, `unique-index-partition-key`, `foreign-table-partition`,
`partition-detach-pending`, `table-lock-unconfirmed`, `invariant-violation`, `invalid-index-*`,
`commit-outcome-unknown`, `budget-lock-exceeded`, `budget-statement-exceeded`, `execution-failed`,
`unqualified-table`, and `table-lock-held`) route as in the table above, with "whatever
was finished" meaning the partitions' key constraints; a `partition-detach-pending` on the first
read of the tree refuses before any partition is touched. The codes of its own route as follows:

| Outcome | Persists | Retry | Orchestrator action |
| --- | --- | --- | --- |
| `not-add-key-constraint` | nothing | no, permanent | The statement is not one `ALTER TABLE` with a single `ADD PRIMARY KEY` or `ADD UNIQUE`; fix the caller, not the database |
| `partitioned-key-unsupported-shape` | nothing | no, permanent | The constraint has no name, or a clause the build cannot carry to every partition's constraint (`INCLUDE`, `NULLS NOT DISTINCT`, `DEFERRABLE`, `INITIALLY DEFERRED`, `WITH (...)`, `USING INDEX TABLESPACE`, `USING INDEX`, `NOT VALID`, `ONLY`, a repeated column). Fix the statement, then re-plan |
| `partitioned-key-parent-conflict` | nothing | no, permanent | The parent already has another constraint under the name, a relation in its schema holds the name the parent's index would take, or a primary key is requested and the parent has one. An operator resolves the parent's constraint or the occupant, then the same statement runs |
| `partitioned-key-unsettled` | every finished key constraint | yes, after a wait | Partitions kept appearing without the key constraint faster than the build covered them. Retry the same statement; if it repeats, involve an operator to stop whatever is creating partitions |
| `partitioned-key-name-taken` | the refused partition is untouched; earlier partitions keep their key constraints | no, permanent | The name the key needs on a partition, for its index and constraint, is held by something that is not the requested key. Nothing is renamed or dropped; an operator renames or drops the occupant, then the same statement resumes |
| `partitioned-key-conflict` | the refused partition is untouched; earlier partitions keep their key constraints | no, permanent | The partition already has a key constraint that conflicts with the requested one: two that match it, one on the same columns of another kind or definition or `DEFERRABLE`, one already attached to a parent's constraint, or another primary key. An operator resolves the partition's constraint, then the same statement resumes |
| `partitioned-key-nullable-column` | nothing when the parent's column allows NULL; otherwise the refused partition is untouched, or keeps a built index with no constraint when a column lost `NOT NULL` during the step, and earlier partitions keep their key constraints | no, permanent | A primary key column allows NULL on the parent or a partition, or its not-null constraint is `NOT VALID` (PostgreSQL 18), so adding the key would scan the table under `ACCESS EXCLUSIVE`. An operator makes the columns `NOT NULL`, or validates the constraint, then the same statement resumes and reuses any built index |
| `data-fault` | earlier partitions keep their key constraints; the failed partition keeps the invalid index its unique build left, with no constraint | yes, once the rows are corrected; never `--restart` | A partition's rows break the key (duplicate values). The returned error is an `*executor.InvalidIndexError` naming the partition (`Table`, in `Schema`) and the invalid index (`Index`), and `migrate.Run`'s failed verdict carries the same facts in `partitioned_index_fault`, as the partitioned index build's does: `index` and `partition`, each schema-qualified with every identifier quoted, and `resumable`. The build gives the parent its constraint only in its last step and removes nothing it made, so there is no parent index for a partition created later to inherit, and the field always says `unwound: false` with no `remaining`. Correct the partition's rows, then run the same statement again: with `resumable: true` (the error's `Cleanup` is `executor.ErrBuildLeftInvalidIndex`) the rerun proves that index abandoned, drops it, builds it again, and resumes; with `resumable: false` the run could not prove the index its own and the field names no partition: inspect the index first ([runbook](invalid-index-recovery.md#a-build-that-failed-on-its-rows-data-fault)) |

### Outcomes of a partitioned foreign key build

`executor.AddPartitionedForeignKey` (and `AddPartitionedForeignKeyAsStep`) adds a `FOREIGN KEY`
to a partitioned table online on PostgreSQL 14 to 17, under the table's advisory lock. It first
gives every partition the foreign key (`ADD FOREIGN KEY ... NOT VALID`, a catalog change, then
`VALIDATE CONSTRAINT`, which scans under `SHARE UPDATE EXCLUSIVE` while writes go on), then adds
the parent's foreign key, which adopts them, in one brief transaction. `migrate --alter`
(`migrate.Run`) routes a lone named `ADD FOREIGN KEY` on a partitioned table to it before
PostgreSQL 18, and `migrate.RunDesired` runs a foreign key a desired file adds as it when the
build admits its shape ([design](partitioned-foreign-key-design.md#routing-from-a-desired-file)); a library caller may call it directly,
`NeedsPartitionedForeignKeyBuild` reads, without the table lock, whether the server needs the
build at all (false from PostgreSQL 18, where the ordinary `NOT VALID` then `VALIDATE` steps
add the foreign key). It answers for the server only, not the statement or the table, so pair
it with `AdmitPartitionedForeignKeyShape`, or use `preflight.RoutesToPartitionedForeignKeyBuild`
when the host already holds the server major and the statement. Its answer is valid only when
its error is nil; on an error, do not route. `AdmitPartitionedForeignKeyShape` checks a
statement's shape without a connection, and `AdmitPartitionedForeignKey` runs the build's checks of the referenced table
and the partition tree in one bounded catalog read, without the table lock. The design is in
[partitioned-foreign-key-design](partitioned-foreign-key-design.md).

Its report's `Leaves` (JSON `leaves`) lists every partition the run gave the foreign key, each with
an `action`: `found` (it already had the validated foreign key), `validated` (it had one `NOT VALID`,
which the run validated), `added` (the run added and validated it), or `adopted` (a sub-partitioned
partition, whose own `ADD FOREIGN KEY` adopted the foreign keys of the partitions under it). The
list holds sub-partitioned partitions as well as leaves, after the leaves and deepest first, so a
host that switches on the action handles all four.

It stops at the first error and keeps every partition's foreign key, and **running the same
statement again resumes from them**: a validated one is found, a `NOT VALID` one is validated
where it stands. A `NOT VALID` foreign key a stop leaves on a partition still enforces new writes
to that partition, so an operator who lists its constraints sees it and leaves it for the rerun.
The codes it shares with the builds above (`not-partitioned-table`, `foreign-table-partition`,
`partition-detach-pending`, `table-lock-unconfirmed`, `invariant-violation`,
`commit-outcome-unknown`, `budget-lock-exceeded`, `budget-statement-exceeded`, `execution-failed`,
and `table-lock-held`) route as in [the partitioned index build
table](#outcomes-of-a-partitioned-index-build), with "whatever was finished" meaning the
partitions' foreign keys. The codes of its own, and `data-fault`, route as follows:

| Outcome | Persists | Retry | Orchestrator action |
| --- | --- | --- | --- |
| `not-add-foreign-key` | nothing | no, permanent | The statement is not one `ALTER TABLE` with a single `ADD FOREIGN KEY`; fix the caller, not the database |
| `partitioned-foreign-key-unsupported-shape` | nothing | no, permanent | The constraint has no name, or a clause the build cannot carry to every partition (an unqualified referenced table, an `ON DELETE SET NULL` or `SET DEFAULT` column list that names a column outside the foreign key or one twice, or any such list on PostgreSQL 14, `NOT VALID`, `ONLY`, a repeated column), or no referenced column list when the referenced table has no primary key, a deferrable one, or one of another number of columns. Fix the statement |
| `partitioned-foreign-key-not-valid-supported` | nothing | no, permanent | The server is PostgreSQL 18 or later, where the ordinary online route works on a partitioned table: run `ADD FOREIGN KEY ... NOT VALID`, then `VALIDATE CONSTRAINT` |
| `partitioned-foreign-key-referenced-table` | nothing | no, permanent | The foreign key references a partitioned table, a foreign table, a view, or a partition of the target. Surface to an operator |
| `partitioned-foreign-key-parent-conflict` | nothing | no, permanent | The parent has another constraint under the name, or the requested foreign key under another name. An operator resolves it, then the same statement resumes |
| `partitioned-foreign-key-name-taken` | nothing when the partition is checked before the first leaf step; otherwise the refused partition is untouched and earlier partitions keep their foreign keys | no, permanent | The name the foreign key needs on a partition is held by another constraint. Nothing is renamed or dropped; an operator renames or drops the occupant, then the same statement resumes |
| `partitioned-foreign-key-conflict` | nothing when the partition is checked before the first leaf step; otherwise the refused partition is untouched and earlier partitions keep their foreign keys | no, permanent | The partition has two foreign keys of the requested definition, one already attached to a parent's, or one the parent's statement could adopt in place of the requested one whose `ON DELETE` column list is not the requested one. An operator drops the extra one, detaches the other parent's, or recreates that foreign key with the requested column list or drops it, then the same statement resumes |
| `data-fault` | the partition's foreign key, `NOT VALID` and enforced for new writes; earlier partitions keep theirs | no, permanent | Rows of the partition break the foreign key (`executor.ErrPartitionedForeignKeyViolation`, naming the partition and the constraint). Correct the rows, then the same statement validates it in place. The server error in the chain carries the offending key value in its detail, so keep it off shared surfaces |
| `partitioned-foreign-key-leaf-changed` | every partition's foreign key | yes | A partition's foreign key was dropped, replaced, or joined by another of the same definition between its own step and the step of the table above it, the parent or a sub-partitioned partition, which rolled back before its `ADD FOREIGN KEY`. Retry the same statement; it decides each partition again. If it repeats, find what else changes the partition's constraints |
| `partitioned-foreign-key-unsettled` | every partition's foreign key | yes, after a wait | Partitions kept appearing without the foreign key faster than the build covered them. Retry the same statement; if it repeats, involve an operator to stop whatever is creating partitions |
| `partitioned-foreign-key-deadlocked` | every partition's foreign key | yes | The server cancelled a step of the build, a leaf's, a sub-partitioned partition's, or the parent's, as one side of a deadlock (SQLSTATE 40P01; `executor.ErrPartitionedForeignKeyDeadlocked`, with the server's error in the chain). The step takes its table's and partitions' locks before the referenced table's, the server's own order, so it meets one only against a transaction that takes a lock on the referenced table, by reading it or writing it, and then writes the partitioned table, or that writes one of the step's partitions and then another. A leaf step takes the leaf's lock and then the referenced table's, so it meets one against a transaction that writes the referenced table and then writes that leaf. The cancelled statement rolled back: its table has no foreign key from it, except a leaf whose `VALIDATE` was cancelled, which keeps the `NOT VALID` foreign key its committed `ADD` made. Retry the same statement; it keeps every partition's finished foreign key, resumes at the leaf or table where the step stopped, and adopts them. If it repeats, find the transactions that touch the referenced table before the partitioned table, such as one that inserts a referenced row and then the row that references it |

### Outcomes of an online `ATTACH PARTITION`

`executor.AttachPartitionOnline` (and `AttachPartitionOnlineAsStep`) runs a reviewed
`ALTER TABLE schema.parent ATTACH PARTITION table FOR VALUES ...` online, under the parent's
advisory lock. A plain `ATTACH PARTITION` scans the new table and the parent's `DEFAULT`
partition, builds the parent's missing indexes, and validates its foreign keys, all under
`ACCESS EXCLUSIVE`. The flow does each of those first while writes go on: a validated `CHECK` on
the new table that implies the bound, the parent's `CHECK`s, its `NOT NULL`s (one helper `CHECK`
covers every such column and is validated once, so the new table is scanned once for all of them,
and each `SET NOT NULL` skips its scan), its indexes built concurrently, its foreign keys added
`NOT VALID` and validated, and last a validated `CHECK` on the `DEFAULT` partition that excludes
the bound. The `ATTACH` then changes only the catalog and
drops both proof `CHECK`s in its own transaction; an `ATTACH` that would still scan or build is
refused rather than run. Were PostgreSQL not to take a proof as implying the bound, the `ATTACH`
would scan that table under `ACCESS EXCLUSIVE`, stopped only by `Budget.Brief`, and still attach
it. The report says whether it did: `AttachPartitionReport.TableScan` is `skipped` when the
`ATTACH` read none of the new table's rows and `not-skipped` when it may have read them, and `DefaultScan`
is the same for the `DEFAULT` partition, or `no-default-partition` when the parent has none or
the table is attached as it. Both are empty on a run that found the table already attached and
ran no `ATTACH`. PostgreSQL reports a skipped scan only in a `DEBUG1` notice, so the attach runs
the `ATTACH` on a session of its own, opened as the pool opens its sessions, with
`client_min_messages = debug1` in that transaction alone, and reads the notices there; the
pool's own settings play no part, and the session is one connection beyond the pool's for the
length of that transaction. The report errs toward `not-skipped`: for a partitioned table the
server names each partition it skipped rather than the table, unqualified, so a partitioned
table whose partitions were skipped one by one, or that shares its name with a partition below
it, reads as `not-skipped`, which means the server did not confirm the skip, not that it scanned. The executed verdict carries the same under `attach_scans`:
`{"table": "skipped", "default_partition": "no-default-partition"}`, both fields always present,
absent when no `ATTACH` ran. A host that records whether an attach blocked reads it there; a
`not-skipped` is not a failure, since the table is attached. `migrate.Run` routes a lone
`ATTACH PARTITION ... FOR VALUES` to it without `--force`, under `Budget.Brief` for the
`ATTACH`, `Budget.Validate` for the proofs, and `Budget.Concurrent` for the index builds, and
its dry run plans the statement with the `online-attach` execution. Before the attach runs,
`migrate.Run` checks the index-build tier on the parent and on the table it attaches (an
unqualified table name resolved as the attach resolves it, on the parent's schema and then
`public`), so a role that is not a member of either table's owner, or lacks `CREATE` in either
table's schema, is refused with `insufficient-privileges` and the exact `GRANT` in `detail`,
nothing given to the table; the dry run does not make that check. The check reads the catalog
before the attach takes its locks: an owner or grant that changes in between ends the run on
the server's permission error, a failed verdict whose earlier steps stay for a rerun. It sets `AcceptDefaultWriteWindow` only when
`Options.AcceptDefaultWriteWindow` names the partitioned table (`--accept-default-write-window
SCHEMA.TABLE`), a typed acknowledgement checked against the resolved target before anything runs
and recorded in the audit log; without it a parent with a `DEFAULT` partition is refused there
(`unsupported-statement`, `by-design`, `cause: default-write-window`, the detail naming the
acknowledgement; an adapter that offers accepting the window as its own action routes on that
cause); a `DEFAULT` bound opens no window and runs online too. That refusal adds nothing, but first
drops an exclusion `CHECK` an earlier run with the window accepted left on the `DEFAULT`
partition, after waiting for its readers and writers. The dry run makes the same catalog
checks the attach makes before it gives the table anything (`migrate.AdmitOnlineAttachCatalog`)
and ends in the same refusal, without dropping that `CHECK`; with the acknowledgement it plans the
attach as executing. So a dry run of an attach ends in a refusal verdict with exit 2, not a plan,
for every refusal the attach makes there: the window, and also a missing table, one that is neither a
plain nor a partitioned table, a partitioned one with a foreign table or a partition whose detach has
not finished below it, is already a partition or inheritance child, or is a plain table with
inheritance children (`attach-partition-table`), and a bound the flow cannot prove
(`attach-partition-bound-unprovable`). A host that builds its own dry run calls
`migrate.AdmitAcceptDefaultWriteWindow` in the place the `Plan` row gives it, before the
stopped-run check, when the operator supplied an acknowledgement; it rejects one that does not
name the table. It then calls `AdmitOnlineAttachCatalog` with `acceptWindow` set to
`acknowledgement != ""`, which is true only for a supplied acknowledgement that check accepted:
the catalog half takes the acceptance as given, and a wrong one would plan an attach whose
`DEFAULT` partition refuses writes inside the new bound. When the attach is admitted, the
function's `DefaultWriteWindow` result is `DefaultWriteWindowAccepted` for an attach that opens
the window; the host sets the statement's `AcceptsDefaultWriteWindow` from it, so the plan it
relays shows the window. The fingerprint does not cover that field, which only explains the plan.
`--force` runs the blocking `ATTACH PARTITION` as written.

`executor.CreatePartitionOnline` (and `CreatePartitionOnlineAsStep`) runs a reviewed bare `CREATE
TABLE name PARTITION OF schema.parent FOR VALUES ...` or `... DEFAULT` through the same flow,
under the same lock. Before it creates anything it makes, in this order, the refusals the run can
make without creating the table: a relation under the name that is not a plain table (described
below), then the refusals that depend only on the parent: a parent that is not partitioned, a
`DEFAULT` partition that is not a plain or partitioned table, or has a partition below it that is
neither, or whose write window is not accepted, any
`DEFAULT` partition for a `DEFAULT` bound (`attach-partition-table`), and a bound the attach cannot
prove, so none of them leaves a table under the name. It then creates the table standalone with the
parent's columns (`CREATE TABLE name (LIKE parent ...)`), recorded as a step of kind `table` with
action `created`, or `found` when a rerun finds the table, and runs the online attach of it with
the `CREATE`'s own bound. The create takes `ACCESS SHARE` on the parent, which blocks no reader or
writer, before it reads the tablespace and access method the parent records for its partitions,
in a READ COMMITTED transaction whatever the session's default isolation. So a `SET TABLESPACE` or `SET ACCESS METHOD` on the parent either commits before that read or waits
for the create, and the table lands where the plain statement would place it. A role without
`CREATE` on that tablespace, other than the database's default, is refused by the server when the
create runs, as the plain statement is: the error carries the server's `*pgconn.PgError` with
SQLSTATE `42501` under `execution-failed`, and nothing is created; grant `CREATE` on the
tablespace, then run the same statement again. A table of that name that holds rows, when the run
first finds it or under the `ATTACH`'s own lock, or that is a partitioned table, when the run first
finds it or when the attach resolves its tables, is refused with `attach-partition-table`: the
`CREATE` makes a new, empty plain partition. A relation of that name that is not a plain table,
such as a partitioned table, an index, or a view, is refused this way before the parent is read,
so the run and the dry run report it rather than the parent's `DEFAULT` write window, which
accepting would not let the create get past. The report records no step for it, and none when
such a relation takes the name after the parent was read, which the create step refuses the same
way. The remedy is to rename or drop that relation, or to give the partition another name. A
statement with any other clause is refused with
`attach-partition-unsupported-shape`. A host that switches on a step's `kind` should treat a kind
it does not know as informational, since new steps may be added.

`migrate.Run` routes a bare, schema-qualified `CREATE TABLE schema.name PARTITION OF
schema.parent FOR VALUES ...` or `... DEFAULT` to it, with no acknowledgement. What a host sees:

- The verdict's `Table` is the partitioned parent and its `Statement` is the `CREATE`; the new
  partition is named only in the detail. A host that locks or reports by `Table` sees the parent,
  which is also the table whose lock the run holds.
- It needs `Options.Connection`, as the online attach does, and returns
  `migrate.ErrConnectionRequired`, with no verdict, when it is unset. A `DEFAULT` bound is now
  created online; earlier the gate refused it as a `capability-boundary` without dialing, so a
  `CREATE TABLE ... PARTITION OF ... DEFAULT` now plans as `online-create-partition` and needs the
  connection too.
- Any acknowledgement (`Force`, `AcceptBlocking`, `AllowDestructive`, `CopySwap.Restart`,
  `CopySwap.BlockWrites`) returns `migrate.ErrCreatePartitionAcknowledgement`, with no verdict and
  nothing executed: the route has no blocking form, discards nothing, and never runs through
  copy-and-swap.
- Its refusals and failures are the online attach's, with the same codes, and running the same
  statement again resumes. An unqualified parent or partition name and any other clause are
  refused at the gate (`unsupported-statement`, `capability-boundary`) before a
  connection is used.
- Its executed verdict carries `attach_scans` as the online attach's does, for the `ATTACH` of
  the table it created, and none when a rerun found that table already attached.
- Its dry run makes the checks the run makes before it reads the parent
  (`migrate.AdmitCreatePartition`) and plans the statement on the parent with the
  `online-create-partition` execution, whose `exec_sql` carries the statement. A parent that is not
  a partitioned table is refused (`unsupported-statement`, `environmental`) by both. The dry run
  does not read the parent's `DEFAULT` partition or anything else the attach decides under its
  lock, nor make the run's privilege and connection checks, so only the run refuses those.
  `migrate.AdmitCreatePartition` replaces `migrate.CreatePartitionDryRunVerdict`, which refused
  every such statement.

The `DEFAULT` partition's proof refuses the writes the parent routes there inside the new bound
from when it is added until the attach commits, so the flow refuses a parent with a `DEFAULT`
partition unless `AttachPartitionOptions.AcceptDefaultWriteWindow` is set, and adds that proof
last. **A run that stops without attaching drops that proof again**, whatever stopped it: a
failed step, the `ATTACH`'s lock budget, a cancelled context, or a lost table lock. The drop runs
under a context of its own, bounded by `HolderWait` plus a short cleanup budget, and appears in
the report as a step of kind `default-proof` with action `dropped`; the report is returned with
the error. If that drop itself fails, the error names the `CHECK` and the `ALTER TABLE ... DROP
CONSTRAINT` that removes it, and an operator runs it unless the table turns out to be attached.

A key of a domain type is proven through the domain's base type: the proofs cast the bound's
values to it, while the values are still checked against the domain's own constraints before
anything is added. A proof's name is derived from its expression, so a proof a release older than
this one left for a domain-keyed parent, which cast to the domain, is not found by a rerun on this
release: the rerun adds its own and drops the older bound proof on the new table, as it drops
every other bound proof there (below). An older `DEFAULT` partition proof left that way stays and
goes on refusing writes routed to the `DEFAULT` partition inside the bound, so before upgrading,
finish or clean up a stopped attach on such a parent, or afterwards drop the older
`pgsprite_attach_default_...` `CHECK` by hand.

Everything else a stop leaves stays on the new table, and **running the same statement again
resumes from it**: the bound proof (a `CHECK` named `pgsprite_attach_bound_...`, enforced for new
rows, refusing only rows the attach would refuse), the parent's `CHECK`s and `NOT NULL`s, the
`NOT NULL` helper (a `CHECK` named `pgsprite_attach_notnull_...`, enforced for new rows in every
column it covers from the moment it is added, which the rerun uses or drops), the built indexes
and key constraints, and the validated foreign keys. One helper covers every `NOT NULL` column, so
the step runs one `ADD` and one `VALIDATE` for all of them, then each column's `SET NOT NULL`,
then one `DROP`. The helper's name is derived from the columns it covers, so a helper left before
the parent's `NOT NULL` columns changed is not the rerun's proof; the rerun drops it once every
column is `NOT NULL`, with any one-column helpers an older release left. A run stopped on that
older release validates once more on this one, because its one-column helpers cannot prove the
combined `CHECK`. The bound proof's name is derived from its expression, which an `ATTACH
PARTITION ... DEFAULT` renders from the parent's other partitions, so a proof an earlier attach of
the table left under another bound, or before those partitions changed, carries another name; it
would refuse rows the table now takes and stay after the attach. Every run drops each such
`pgsprite_attach_bound_...` `CHECK` on the table before it adds its own, whatever the statement's
bound, and reports each as a `dropped` step. A rerun that finds the table already attached drops
any proof still there and reports each as a `dropped` step. Under a `DEFAULT` bound it renders no
proof first, so another partition's unfinished detach does not refuse it, and it drops every
`pgsprite_attach_bound_...` `CHECK` on the table. To give up on the table instead of
rerunning, see [abandoning a stopped attach](#abandoning-a-stopped-attach).

| Outcome | Persists | Retry | Orchestrator action |
| --- | --- | --- | --- |
| `attach-partition-unsupported-shape` | nothing | no, permanent | The statement is not one `ATTACH PARTITION ... FOR VALUES` or `ATTACH PARTITION ... DEFAULT` on a schema-qualified parent (another statement, or an unqualified parent), or, for `CreatePartitionOnline`, not a bare `CREATE TABLE ... PARTITION OF ... FOR VALUES` or `... DEFAULT`. Fix the statement |
| `attach-partition-table` | nothing added; a proof an earlier run left on the `DEFAULT` partition is dropped | no, permanent | The new table is missing, neither a plain nor a partitioned table, a partitioned one with a foreign table or a partition whose detach has not finished below it, already a partition or inheritance child, a plain table that has inheritance children, or its columns differ from the parent's by name, type, or collation; or the statement attaches a `DEFAULT` partition to a parent that already has one; or the `DEFAULT` partition is not a plain or partitioned table, or has a partition below it that is neither, such as a foreign table; or, for `CreatePartitionOnline`, a table of that name holds rows or is a partitioned table. The dry run reports a missing table, one that is neither a plain nor a partitioned table, a partitioned one with a foreign table or an unfinished detach below it, a child table, and a plain table with inheritance children as the same refusal (`AdmitOnlineAttachCatalog`). The inheritance refusal is an `*executor.InheritanceChildrenError`, whose `Count` and `Named` give how many children the table has and the first five by name. An operator fixes the table, then the same statement runs |
| `attach-partition-default-window` | nothing added; a proof an earlier run left on the `DEFAULT` partition is dropped | no, permanent | The parent has a `DEFAULT` partition and the caller did not accept its write window. On `ATTACH PARTITION` this is the refusal with `cause: default-write-window`: set `AcceptDefaultWriteWindow`, or detach the `DEFAULT` partition first. The online create of a partition (`CREATE TABLE ... PARTITION OF`) takes the same acknowledgement, naming the parent, and without it is refused the same way before the table is created |
| `pool-too-small` | nothing | no, permanent | The pool holds fewer connections than a concurrent index build needs; refused before the lock is taken. Resize the pool |
| `data-fault` | the new table's work so far, its bound proof `NOT VALID`; never the `DEFAULT` partition's proof | no, permanent | Rows of the new table fall outside the bound or break a `CHECK` of the parent, or rows of the `DEFAULT` partition fall inside the bound; for an `ATTACH PARTITION ... DEFAULT`, rows of the new table belong to other partitions of the parent, so move them into those partitions (the `*executor.AttachProofViolationError`'s `DefaultBound` is set); the error names the table and the `CHECK`, and carries SQLSTATE `23514` (`check_violation`). Move or correct those rows, then rerun |
| `attach-partition-bound-unprovable` | nothing added; a proof an earlier run left on the `DEFAULT` partition stays | no, permanent | The partition key (a composite type or a domain over one, a nondeterministic collation, a collatable type under hash partitioning; see [partition keys the online attach proves](#partition-keys-the-online-attach-proves)) or the statement's bound is one the flow cannot prove ahead of the attach: a `DEFAULT` bound beside another partition whose bound is one of these, or under a hash-partitioned parent, a bound of another strategy than the key's, values that do not match the key's columns or that its type, or a constraint of its domain, rejects, an empty range, a `NULL` or an expression where a constant is required, `MINVALUE` or `MAXVALUE` in a list, or a list of more than 100 values the proof cannot match. The dry run reports it as the same refusal (`AdmitOnlineAttachCatalog`). Fix the statement, or surface to an operator when the key is the cause |
| `attach-partition-proof-name-taken`, `attach-partition-column-missing`, `attach-partition-not-null-not-valid`, `attach-partition-column-row-type`, `attach-partition-index-unsupported` | the new table's work so far; the `DEFAULT` partition's proof dropped | no, permanent | Something on the new table or the parent stands in the way of an online attach, and the code names it: a constraint holding a name a `CHECK` needs, a column the parent declares `NOT NULL` that the table lacks, a `NOT VALID` not-null constraint, a nullable composite column, or an `EXCLUDE` or `DEFERRABLE` key of the parent. An operator resolves it, then the same statement resumes. A parent index or key the attach cannot give the table is normally refused before the table is given anything, as an `unsupported-statement`, `capability-boundary` verdict that `migrate.AdmitOnlineAttachCatalog` reports too; it reaches this code as a stop only when it was added to the parent while the run worked. So is a column the parent declares `NOT NULL` that the table has as a nullable composite column, refused as `unsupported-statement`, `capability-boundary`, or, on PostgreSQL 18, with a `NOT VALID` not-null constraint, refused as `unsupported-statement`, `environmental`; either reaches its code as a stop only when the parent or the table gained it while the run worked |
| `attach-partition-under-another-bound` | nothing added; the table and any proof an earlier run left, on it or on the `DEFAULT` partition, stay | no, permanent | The table is already a partition of the parent under another bound. Surface to an operator |
| `attach-partition-parent-changed` | the new table's work so far; the `DEFAULT` partition's proof dropped | yes | The parent's `CHECK`s or `NOT NULL` columns changed during the run. Rerun the same statement; if it repeats, find what else changes the parent |
| `attach-partition-not-ready` | the new table's work so far; the `DEFAULT` partition's proof dropped | yes | Something removed what an earlier step gave the new table or the `DEFAULT` partition, or the `DEFAULT` partition changed, before the `ATTACH`, which would then have scanned or built; it ran nothing. Rerun the same statement; if it repeats, find what else changes them |
| `budget-lock-exceeded`, `budget-statement-exceeded`, `cancelled-by-caller`, `commit-outcome-unknown` | the new table's work so far; the `DEFAULT` partition's proof dropped unless the table is attached | yes | Rerun the same statement; it resumes. After `commit-outcome-unknown` the rerun finds the table attached or attaches it. When dropping the `DEFAULT` partition's proof after another stop runs out of budget, the budget code is reported even when that stop was permanent; the rerun finishes the drop and then reports the permanent code |
| `invalid-index-own-leftover` with `cancelled-externally` inside | the new table's work so far, and the invalid index the stopped build left; the index step runs before the `DEFAULT` partition's proof is added, so there is none to drop | yes | A host stopped one of the index step's concurrent builds on a plain table, or a key's leaf build, with `Tracker.CancelBuild`, or an operator cancelled its backend. Rerun the same statement when the attach is wanted again: the rerun proves the invalid index abandoned, removes it, and builds it again |
| `cancelled-externally` | the new table's work so far, and the invalid index of the leaf build the stop interrupted; for a parent's unique index, not the table's `ON ONLY` index unless partition indexes are attached under it or the cleanup could not remove it | yes | As in the row above, for a new table that is itself partitioned, whose index step runs the [partitioned index build](#outcomes-of-a-partitioned-index-build) on it. That build's `ON ONLY` unique index on the table would be cloned, valid, onto every partition created under the table, so after the stop the attach drops it when nothing is attached under it, within 10 s, as the build does ([in an online attach](partitioned-index-build-design.md#in-an-online-attach)). `*executor.PartitionedIndexCancelError` names what it removed, kept, or left, each one left with its `DROP INDEX`, and `migrate.Run`'s failed verdict carries the same lists in `partitioned_index_cancel`, as for the build. Rerun the same statement: it creates the index again, recovers the leaf's invalid index, and attaches. A caller's stop of the same step is `cancelled-by-caller`, with the same cleanup and error |
| `partitioned-key-name-taken`, `partitioned-key-conflict`, `partitioned-key-nullable-column` | the new table's work so far; the index step runs before the `DEFAULT` partition's proof is added, so there is none to drop | no, permanent | The parent's `PRIMARY KEY` or `UNIQUE` constraint reaches the new table through the partitioned key build's leaf step, and the new table stands in its way: a relation or constraint holds the name the key needs, the table already has a key constraint that conflicts with the parent's, or a primary key column allows NULL. Its error names the table to attach. An operator resolves it, then the same statement resumes |
| `invariant-violation`, `table-lock-unconfirmed`, `table-lock-held`, and the index step's own codes | as for the row above | as in [the partitioned index build table](#outcomes-of-a-partitioned-index-build) | Route as there. A lost table lock while the index step builds a partitioned table's index drops nothing and returns the same `*executor.PartitionedIndexLockLostError`, whose `Leftovers` name the table's `ON ONLY` index and the interrupted leaf's index, each with its `DROP`; `migrate.Run`'s failed verdict carries them in `partitioned_index_lock_lost`. A stop of a plain table's index build, a key's leaf build, and a data fault fill neither field |
| the foreign key step's own codes (`partitioned-foreign-key-conflict`, `partitioned-foreign-key-referenced-table`, `partitioned-foreign-key-name-taken`) and its `data-fault` with SQLSTATE `23503` | as for the row above | as in [the partitioned foreign key build table](#outcomes-of-a-partitioned-foreign-key-build) | Route as there. Here `partitioned-foreign-key-referenced-table` means a parent foreign key references a partitioned table and the table to attach is itself partitioned; a plain table is given such a key. `partitioned-foreign-key-conflict` also covers two foreign keys of the parent that differ only in their `ON DELETE` column list, which the attach does not compare: an operator drops one of the two, or runs the plain blocking `ATTACH PARTITION`. It also covers a `NOT VALID` foreign key on the table that differs from the parent's only in that list, which the attach adopts and validates under its lock from PostgreSQL 18 and pg-sprite's check before the `ATTACH` counts on 15 to 17: an operator recreates it with the parent's list, which the error names, or drops it, then the same statement resumes. The step decides every parent foreign key before it adds the first, so this refusal adds no foreign key; the proof, `NOT NULL`, and index steps before it keep what they built |

Rows that break a proof `CHECK` stop the run with an `*executor.AttachProofViolationError`,
which a host reads with `errors.As` rather than parsing the error text.
`executor.AttachPartitionOnline` and `AttachPartitionOnlineAsStep` return it, and `migrate.Run` returns it wrapped beside the
failed verdict, so `errors.As` finds it from either. `Schema` and `Table` name the table the
`CHECK` is on, `Constraint` its exact name, and `Kind` which proof it is
(`AttachProofViolationBound`, `AttachProofViolationDefault`, `AttachProofViolationParent`, or
`AttachProofViolationNotNull`). Under a parent that is itself a partition the bound proof also
carries the parent's own partition constraint, and `ParentIsPartition` is set: the rows may lie
inside the bound and outside that constraint, under another partition of an ancestor, so a host
names both. A host that meets a `Kind` it does not know treats it as rows to
fix on the table and `CHECK` the error names. For the `DEFAULT` partition's proof, `DropErr` is
the failure of the step's own drop of the `CHECK`; the run tries the drop once more before it
returns, and the returned error says whether that drop removed it. The outcome code is
`data-fault` unless `DropErr` carries a failure `executor.OutcomeCode` ranks higher, such as
`budget-lock-exceeded` when the drop ran out of its lock budget, so read the code from
`OutcomeCode`; the type has no `Code` method. The failed verdict's detail, and so the CLI's
`--json` output, carries none of these as fields: a wrapper of the CLI has only the message.

The index step's `ADD CONSTRAINT ... USING INDEX` and the foreign key step's `ADD ... NOT VALID`
request their locks without waiting outside the lock queue, so `HolderWait` does not cover them;
the pool's `lock_timeout` bounds each. A host that drives the flow as a step of its own run
through `AttachPartitionOnlineAsStep` sees each statement on the tracker, and, while one of the
index step's concurrent builds runs, that build as the step's statement with its live progress
(operation `concurrent-index-build`, the server's phase and counters); `Tracker.CancelBuild` stops it,
with the outcome in the `invalid-index-own-leftover` row above, or, on a new table that is itself
partitioned, the `cancelled-externally` row after it. A rerun that first removes an
earlier build's invalid index shows the build only once that removal is done, and a key's
`ADD CONSTRAINT ... USING INDEX` shows as a brief statement after its build. An attach can run
several builds in a row, and between two of them no build is running, so `CancelBuild` returns
`progress.ErrNoActiveBuild` and the next build still starts: to stop the whole attach, retry
`CancelBuild` while the run is alive, or end the run's context. `AddPartitionedKeyAsStep`
hands its tracker to each leaf's key build the same way: the build shows with its live progress
and `CancelBuild` stops it, with the same outcome. The progress shown is the current leaf's
build, so its counters and percent start again at zero when the next leaf's build starts, while
the step number stays the same. The codes are in [execution-model](execution-model.md#outcome-codes).

#### Partition keys the online attach proves

The online attach and the online create prove the bound ahead of the `ATTACH`, so it scans
neither table, for a partition key whose every column is one of these:

- a plain column under its own collation, or under one the key names, such as
  `RANGE (word COLLATE "C")` or a collation created in the application's schema;
- a plain column that names a non-default operator class, such as `text_pattern_ops`,
  `varchar_pattern_ops`, or `bpchar_pattern_ops`, with or without a `COLLATE`;
- a key expression, under its own collation or one the key names, and with its type's default
  operator class or one the key names, such as `RANGE (lower(word) COLLATE "C")` or
  `RANGE (lower(path) text_pattern_ops)`.

The proofs compare under the key's collation, and a range bound whose lower side does not sort
below its upper side under that collation, such as `FROM ('a') TO ('M')` under `"C"`, is an
empty range and refused. The flow refuses these keys with `attach-partition-bound-unprovable`
before it adds anything:

- a column of a composite type, or of a domain over one;
- a column under a nondeterministic collation;
- a collatable column under hash partitioning;
- a key expression that names a `COLLATE` or an operator class and that the parser's deparser
  cannot print back as it parsed it, such as `RANGE (((ARRAY[word, word])[1]) COLLATE "C")`.

A plain key column or a key expression that names a `COLLATE` or a non-default operator class
is proven, not refused, except for the last case above: a host that pre-screens such keys,
routes them to a blocking attach, or caches them as not attachable online can drop that branch
and match `attach-partition-bound-unprovable` instead.

#### Abandoning a stopped attach

A host that abandons a stopped attach instead of rerunning it lists the proof `CHECK`s the run left
with `executor.AttachLeftovers(ctx, pool, pt, sql)`, on the same preflighted parent and statement:
one `AttachLeftover` per proof `CHECK` the attach added and left, with its `kind` (`bound-proof`,
`default-proof`, or `not-null-helper`; a vocabulary of its own, separate from a report step's
`kind`), table, constraint name, and whether it is still `NOT VALID`. Each of them goes on refusing
new rows until it is dropped. The list takes no lock and changes nothing.
`executor.DropAttachLeftovers(ctx, cfg, pool, pt, sql, leftovers, holderWait)` drops the ones the
host was shown, under the parent's table lock (a run in progress is `table-lock-held`), each in a
brief transaction under the pool's budgets after a wait outside the lock queue of at most
`holderWait`. It returns, once each and in the order asked, the entries it found under the lock and took off;
one another session dropped between that read and its drop is reported too, and one already gone
when the call starts is skipped. Pass the entries back as
listed: they are plain JSON, matched by `kind`, schema, table, and constraint name, and `validated`
is read again, so a stored copy that has gone stale is still found. The statement must be the one
that produced the list, since the names are derived from it. On an error, nothing after the
refused entry is dropped, and the result holds only the drops the call confirmed: a drop whose
`COMMIT` outcome is unknown is not in it, though the `CHECK` may be gone. So after an error, list
again rather than record the result as complete. Both calls also return the admission and table
refusals of the attach itself, with the codes in the table above.

A `CHECK` is taken for the attach's only by the name the flow derives. The bound proof and the
`DEFAULT` partition's proof are taken by their reserved name alone (`pgsprite_attach_bound_...`,
`pgsprite_attach_default_...`), as the flow takes them, so a `CHECK` of another expression created
under that name is listed and dropped as the proof. Every other `CHECK` on the new table under the
`pgsprite_attach_bound_` prefix is listed as a `bound-proof` too, under its own name: an earlier
attach of the table under another bound, or a `DEFAULT` attach before the parent's partitions
changed, left it, and the attach would drop it. The `NOT NULL` helper's name is derived from the
expression the server prints for it, so a `CHECK` of another expression under its name, or a
constraint that is not a `CHECK` under any listed name, is refused as
`attach-partition-proof-name-taken` and left as it is.

The names are derived from the statement as this release renders its bound, so keep the statement
with the run's record and clean up before upgrading pg-sprite: a release that renders the bound
differently lists no entry for a `DEFAULT` partition proof or `NOT NULL` helper an older release
named, while a bound proof on the new table is listed by its prefix whatever its name. The list covers only the proof
`CHECK`s. Everything else the run gave the table stays and is not listed: the parent's indexes and
key constraints, its foreign keys (enforced for new rows from the moment they are added), the
columns set `NOT NULL`, an invalid index a cancelled build left, and the copies of the parent's
`CHECK`s, which carry the parent's names. An empty list therefore does not mean the table is back
to what it was; drop those by hand if the table will not be attached. The CLI has no command for
this.

A host that abandons a stopped online create of a partition (`CREATE TABLE ... PARTITION OF`)
passes both calls the `ATTACH` the create ran, not the `CREATE`, which they refuse as
`attach-partition-unsupported-shape`: `statement.CreatedPartition(sql)` returns it as the
`AttachSQL` field of its result, and it names the table and parent as the `CREATE` spells them, so
it resolves to the table the run created. Neither call lists or drops that table itself: the empty
standalone table the create made, and whatever the attach gave it before it stopped, is the host's
to drop.

### Wiring the build through `migrate.Run` and `migrate.RunDesired`

A `CREATE INDEX` on a partitioned table that reaches `migrate.Run` or `migrate.RunDesired` runs
as this build; the plan statement carries `execution: partitioned-index-build`. The same wiring
serves the key build, which both route a lone `ADD PRIMARY KEY` or `ADD UNIQUE` on a
partitioned table to (`partitioned-key-build`), and the foreign key build, which both route
a foreign key on a partitioned table to before PostgreSQL 18 (`partitioned-foreign-key-build`),
and the online attach, which `migrate.Run` routes a lone `ATTACH PARTITION ... FOR VALUES` to
(`online-attach`), and the online create of a partition, which `migrate.Run` routes a bare
`CREATE TABLE ... PARTITION OF ... FOR VALUES` or `... DEFAULT` to (`online-create-partition`), and the online retype of a partitioned table's columns, which `migrate.Run` routes an `ALTER TABLE` of
`ALTER COLUMN TYPE`s that plain or unique partitioned indexes read to (`partitioned-retype`).
Each build takes
the parent's table lock on a dedicated session, which the pool cannot supply, so the adapter
sets `migrate.Options.Connection` to the `dbconn.Config` the pool was dialed with. It must
reach the pool's database: the lock is an advisory lock, and an advisory lock excludes only
sessions of the database it was taken in. The CLI sets it; a library caller that builds
`Options` by hand does it itself. A statement that needs no dedicated session never reads it.
A caller that sets `dbconn.Config.RequirePQTLS` on its pool sets it on
`Options.Connection` and `Options.CopySwap.Connection` too: each `Config` holds only the
connections dialed from it, and the run does not compare their TLS settings, so a session
dialed from one without it connects over whatever TLS that `Config` allows. A connection the
requirement refuses fails with an error that matches `errors.Is(err, dbconn.ErrNoPQTLS)`: it
is permanent, `dbconn.Retryable` reports it as not transient, and the fix is the server's TLS
configuration or, when the message says so, this process's `GODEBUG`, so route it as a
wiring failure, not as an outcome to retry.

Two wiring errors stop the run with no verdict and nothing executed. Both are mistakes no retry
corrects, so fix the wiring rather than routing either as an outcome:

| Error | How to recognize it | Cause and fix |
| --- | --- | --- |
| `migrate.ErrConnectionRequired` | `errors.Is(err, migrate.ErrConnectionRequired)` | `Options.Connection` is unset and the statement runs as one of the builds above, or a row security change goes through `migrate.RunRowSecurity`, `migrate.RunReviewedRowSecurity`, or `migrate.RunReviewedCreateWithRowSecurity`, which take the table's lock the same way. Set it to the config the pool was dialed with |
| `*migrate.PartitionedIndexConnectionMismatchError` | `errors.AsType[*migrate.PartitionedIndexConnectionMismatchError](err)` | `Options.Connection` reaches another database than the pool, whether another database of the cluster or one of the same name on another cluster. Point it at the pool's database |

The mismatch error names `Options.Connection` and carries the database name and the cluster's
system identifier on both sides: `PoolDatabase` and `PoolCluster` for the pool,
`ConnectionDatabase` and `ConnectionCluster` for the connection. A connection that could not be
opened or identified is an ordinary error, not either of these.

`migrate.RunDesired` checks the wiring for the whole plan before its first statement, so a
native statement planned ahead of the index, such as an `ADD COLUMN`, never commits first. The stop is a failed result that carries the plan and no verdicts, with the
error returned alongside. `migrate.Run` checks it before the statement's first step. The build
checks again when it runs.

An adapter that enumerates `executor.Codes()` exhaustively must map every row above; the set
is the contract, and [execution-model](execution-model.md#outcome-codes) is its canonical
list. The design is in [partitioned-index-build-design](partitioned-index-build-design.md).

## Outcomes of a partitioned key build

A lone `ALTER TABLE ... ADD CONSTRAINT name {PRIMARY KEY | UNIQUE} (columns)` on a partitioned
table that reaches `migrate.Run` runs as `executor.AddPartitionedKey`: each partition's unique
index is built concurrently and given the constraint, then the parent's `ADD CONSTRAINT` adopts
them in one brief transaction. The `migrate --dry-run` plan statement carries
`execution: partitioned-key-build` (plan `format_version` 27). It needs `migrate.Options.Connection`
for its table lock session exactly as the partitioned index build does, with the same two wiring
errors. A key a desired file adds plans the same way: the `diff` plan statement carries
`execution: partitioned-key-build`, schema-qualified and named, under the same `format_version`
27, and `migrate.RunDesired` runs it through `migrate.Run` with the verdicts below, checking
`Options.Connection` for the whole plan before its first statement. A desired key whose shape
the build refuses, such as a `DEFERRABLE` one, is not routed: its plan statement stays refused
with `unsupported-partitioned-parent`. A primary key over a column the table allows to be `NULL`
is planned after the `SET NOT NULL` the file implies, so `partitioned-key-nullable-column` is
not reached from a desired file unless the column loses `NOT NULL` between the two statements.
`migrate.RunDesired` also runs the build's catalog admission for every key the plan routes
before its first statement (`migrate.AdmitPlanPartitionedKeys`, which `migrate --desired
--dry-run` calls too): a key that lacks a partition key column refuses the whole plan with the verdict the table below gives it, so a statement
planned ahead of the key never commits first. A host that assembles its own report routes a
desired plan's keys with `plan.RouteDesiredPartitionedKeyBuilds`, which routes only shapes the
build admits; `plan.RoutePartitionedKeyBuilds` is the imperative dry run's router, which routes
every key and relies on the build's admission afterward.
A forced run meets
cause `parent-blocking-index-build`, and `ADD CONSTRAINT ... USING INDEX` meets
`parent-index-adoption`, as before.

The build stops at the first error and keeps every partition constraint it finished; **running
the same statement again resumes from there.** `migrate.Run` maps its stops as follows; every
refusal row executed nothing and exits 2:

| Executor code | Verdict | Orchestrator action |
| --- | --- | --- |
| `not-add-key-constraint`, `partitioned-key-unsupported-shape` | refused, `unsupported-statement`, `capability-boundary`; the dry run reports it too | The statement is not a lone named key over plain distinct columns (an unnamed constraint, `INCLUDE`, `NULLS NOT DISTINCT`, `DEFERRABLE`, `WITH (...)`, `USING INDEX TABLESPACE`, `NOT VALID`, `ONLY`, or a repeated column); change the statement |
| `unique-index-missing-partition-key` | refused, `unsupported-statement`, `by-design`; the dry run reports it too | The key lacks a partition key column, or the partition key is under another collation or operator class than the column's own (`Mismatched`); PostgreSQL rejects it. Add the missing columns to the key. A constraint cannot name a collation or an operator class, so for a mismatch build a unique index that names the key's with `CREATE UNIQUE INDEX` instead, or partition by the column's own collation and default class |
| `partitioned-key-parent-conflict`, `partitioned-key-nullable-column` | refused, `unsupported-statement`, `environmental`, when returned before the build changed anything; otherwise failed with the code. The dry run does not read these: it reports `execute` with `partitioned-key-build`, and the apply refuses | The parent already has a primary key, another object under the name, or a primary key column allows `NULL`; change the table (drop or rename the occupant, `SET NOT NULL` first), then rerun |
| `partitioned-key-name-taken`, `partitioned-key-conflict`, `foreign-table-partition`, `partition-detach-pending` | failed with the code; the dry run does not read these and reports `execute` | Something on a partition stands in the way (an occupant of the derived name, a conflicting or `DEFERRABLE` key, a foreign table, a `DETACH PARTITION ... CONCURRENTLY` left unfinished); an operator removes it or finishes the detach with `FINALIZE`, then the same statement resumes |
| `partitioned-key-unsettled` | failed with the code | Partitions kept appearing; retry the same statement |
| `not-partitioned-table`, `invariant-violation`, `invalid-index-*`, `commit-outcome-unknown`, `budget-*`, `table-lock-held` | failed, as for the partitioned index build above | Route as in [the partitioned index build table](#outcomes-of-a-partitioned-index-build) |
| `data-fault` | failed with the code and `partitioned_index_fault` (`build: "key"`, `index`, `partition`, `resumable`, `unwound: false`, no `remaining`), with no `abandoned` or `failed_step`; the `detail` names the invalid index, and the partition when `resumable` is true, and says the partitions that got the key before the stop keep their constraints and the parent has none | Route on `partitioned_index_fault` as the key build's own `data-fault` row above says: correct the rows, then run the same statement again; never `--restart` |

"Before the build changed anything" means before any partition got the key and before any
partition's concurrent index build began: that build commits before the partition's constraint
does, so a stop between the two leaves an index without its constraint, and the verdict is
failed. Whether a stop is refused or failed is therefore a matter of timing, not of a different
fault. A failed verdict never claims nothing changed: earlier partitions' constraints, or a
partition's index without its constraint, may have committed, so inspect the constraints and
indexes of the table and its partitions, then rerun; the rerun reuses a built index. An `execute`
plan for a partitioned key is not a guarantee the apply runs: the parent's checks are read only
under the build's lock.
The codes are in [execution-model](execution-model.md#outcome-codes); the design is in
[partitioned-index-build-design](partitioned-index-build-design.md#primary-key-and-unique-constraints).

## Outcomes of a partitioned foreign key build

On PostgreSQL 14–17, a lone `ALTER TABLE ... ADD CONSTRAINT name FOREIGN KEY (columns)
REFERENCES schema.table (columns)` on a partitioned table that reaches `migrate.Run` runs as
`executor.AddPartitionedForeignKey`: each partition is given the foreign key `NOT VALID` and
validated while writes continue, then the parent's `ADD CONSTRAINT` adopts them in one brief
transaction that also holds `ACCESS EXCLUSIVE` on the referenced table. The `migrate --dry-run`
plan statement carries `execution: partitioned-foreign-key-build` (plan `format_version` 28). It
needs `migrate.Options.Connection` for its table lock session exactly as the partitioned index
build does, with the same two wiring errors. On PostgreSQL 18 the same statement runs as the
ordinary `NOT VALID` then `VALIDATE` sequence. A foreign key a desired file adds to a
partitioned table takes the same route: `diffplan.Plan` gives its `add-foreign-key` statement the
execution `partitioned-foreign-key-build`, and `migrate.RunDesired` runs it with the verdicts
below, after checking `migrate.Options.Connection` and the build's catalog refusals before any
statement runs (`migrate.AdmitPlanPartitionedForeignKeys`): a referenced table the build does not
take refuses the whole plan (`unsupported-statement`,
`capability-boundary`), and a foreign-table partition or a pending detach stops it as a failed
result with no verdict, so nothing planned ahead of the foreign key commits. `migrate --dry-run`
and `migrate --desired --dry-run` report the same refusal. A desired foreign
key whose shape the build does not carry is planned refused instead (`unsupported-partitioned-parent`,
class `environmental`). A forced run runs the plain
statement as written, and a submitted `NOT VALID` meets `unsupported-partitioned-parent`, cause
`parent-not-valid-foreign-key`, as before.

The build stops at the first error and keeps every partition foreign key it finished; **running
the same statement again resumes from there.** `migrate.Run` maps its stops as follows; every
refusal row executed nothing and exits 2:

| Executor code | Verdict | Orchestrator action |
| --- | --- | --- |
| `not-add-foreign-key`, `partitioned-foreign-key-unsupported-shape` | refused, `unsupported-statement`, `capability-boundary`; the dry run reports it too | The statement is not a lone named foreign key the build can carry to every partition (an unnamed constraint, an unqualified referenced table, an `ON DELETE` column list that names a column outside the foreign key or one twice or any such list on PostgreSQL 14, `ONLY`, a repeated column, or no referenced column list when the referenced table has no primary key, a deferrable one, or one of another number of columns); change the statement |
| `partitioned-foreign-key-parent-conflict` | refused, `unsupported-statement`, `environmental`, when returned before any partition got the foreign key; otherwise failed with the code | The parent already has another constraint under the name, or the same foreign key under another name; drop or rename it, then rerun |
| `partitioned-foreign-key-referenced-table` | refused, `unsupported-statement`, `capability-boundary`, when returned before any partition got the foreign key; otherwise failed with the code; the dry run reports the refusal too, and a desired-state run refuses the whole plan before any statement runs | The referenced table is partitioned, foreign, a view, or inside the tree, which the build does not take yet |
| `partitioned-foreign-key-name-taken`, `partitioned-foreign-key-conflict`, `foreign-table-partition`, `partition-detach-pending` | failed with the code; for `foreign-table-partition` and `partition-detach-pending`, a desired-state run stops the whole plan before any statement as a failed result with no code, and `migrate --dry-run` returns the same error: match the wrapped error with `errors.Is` against `executor.ErrForeignTablePartition` or `executor.ErrPartitionDetachPending` | Something on a partition stands in the way (another constraint under the derived name, more than one matching foreign key, a foreign key the parent could adopt instead whose `ON DELETE` column list is not the requested one, a foreign table, an unfinished detach); an operator removes it, or recreates that foreign key with the requested column list, then the same statement resumes |
| `data-fault` with `sqlstate` `23503` | failed | A partition's rows break the foreign key; `server_error` names the partition. Correct the rows, then rerun; the partitions already validated are not redone |
| `partitioned-foreign-key-unsettled` | failed with the code | Partitions kept appearing; retry the same statement |
| `partitioned-foreign-key-deadlocked` | failed with the code | A step of the build, a leaf's, a sub-partitioned partition's, or the parent's, was cancelled as one side of a deadlock and rolled back; retry the same statement, which resumes from every partition's finished foreign key and adopts them |
| `partitioned-foreign-key-not-valid-supported` | failed with the code | The server is PostgreSQL 18 or later, which `migrate.Run` does not route to the build; it appears only if the server changed between the routing and the build. Rerun, and the ordinary route runs |
| `not-partitioned-table`, `invariant-violation`, `commit-outcome-unknown`, `budget-*`, `table-lock-held` | failed, as for the partitioned index build above | Route as in [the partitioned index build table](#outcomes-of-a-partitioned-index-build) |

A failed verdict never claims nothing changed: earlier partitions' foreign keys may have
committed, so inspect the foreign keys of the table and its partitions, then rerun. The codes are
in [execution-model](execution-model.md#outcome-codes); the design is in
[partitioned-foreign-key-design](partitioned-foreign-key-design.md).

## Execution-mode verdicts and direct execution

SchemaBot records a per-statement **execution-mode verdict** on each planned `TableChange`:
empty means the engine's default path, `blocked` means the engine deterministically refuses
(the apply will fail), and `direct` means a standing `direct_execution` policy routes the
refused statement to native DDL run directly on the target. The verdict vocabulary lives in
[`pkg/engine`](https://github.com/block/schemabot/blob/main/pkg/engine/engine.go), so the
adapter speaks it without touching anything MySQL-specific, and the engine-adoption contract
is codified upstream in SchemaBot's
[direct-execution doc](https://github.com/block/schemabot/blob/main/docs/direct-execution.md#engine-compatibility)
— written with PostgreSQL explicitly in mind (it names the `pg_class.reltuples = -1` sentinel
and PostgreSQL `lock_timeout`). Contract points for the PostgreSQL adapter:

- **A rerun detach that finds nothing to do.** An `executed-natively` verdict with `already_detached: true` ran nothing: the named partition was already a table of its own with the table's columns ([execution model](execution-model.md)), and `executed_sql` is empty for that reason, not because the submitted form ran as-is. Record it as done without recording a statement as run; the `partition-detach-interrupted` row below is the rerun that leads here. A library caller of `executor.RunSequence` reads the same from `StepReport.AlreadyDetached` on a nil error.
- **A `SET NOT NULL` on a column already `NOT NULL`.** An `executed-natively` verdict with `already_not_null: true` ran nothing: the column was already `NOT NULL` on the table and every table below it, with no helper check of an earlier run left, and `executed_sql` is empty for that reason. Record it as done without recording a statement as run. The run still checks the role's privileges first, so a role that could not run the statement gets `insufficient-privileges`, as for a column that allows `NULL`.
- **A `SET TABLESPACE` on a partitioned parent.** An `executed-natively` verdict with `partition_default_tablespace` set, the tablespace with its identifier quoted (`"archive"`, and `"My""ts"` for a name holding a double quote, which is doubled), moved nothing: the parent now records that tablespace as the default for partitions created later, and every existing partition and index stays in the tablespace it was in. Record the change as a new default, not as a move of the table's data. Moving an existing partition is a `SET TABLESPACE` on that partition, a rewrite pg-sprite does not carry online: it routes to copy-and-swap, which does not carry a tablespace move, so it runs only as the blocking statement under `--force`. The field is absent on every other verdict, including a `SET TABLESPACE` on a table with a heap of its own, which moves the table. The plan report does not carry it; at review time the statement shows as a native step with reason `metadata-only`, which is what a host keys on to say beforehand that no existing partition will move.
- **A check constraint replaced under its own name.** `DROP CONSTRAINT c, ADD CONSTRAINT c CHECK (...)` runs online with `migrate --alter`, which reads the live table, and is refused with the `split-statement` guidance by offline `suggest`, which cannot tell the dropped constraint is a check ([suggest report](suggest-report.md)). A host that lints offline in review and applies online should not read that offline refusal as final. Show what runs from the plan's statement-level `exec_sql`: the `ADD`'s decision carries the whole sequence in its `safer_sql`, the drop included, and the drop's decision carries none ([plan report](plan-report.md)).
- **Refusal source.** On the Spirit side the refused-statement signal is Spirit's own refusal;
  here it is pg-sprite's classify verdict. `Plan` maps a pg-sprite *refuse* →
  `engine.ExecutionModeBlocked` with the refusal reason as `ModeReason`. Only after that
  mapping could a direct-execution policy upgrade the verdict to `direct` — and the v1
  decision is that PostgreSQL targets do **not** get `direct_execution` at all: on MySQL a
  small-table direct ALTER blocks only writes, but the PostgreSQL native route holds
  `ACCESS EXCLUSIVE` and blocks reads too, so the policy's risk framing does not transfer.
- **Recommended call sequence: dry-run, then apply.** The typed manual path for a
  rewrite-required refusal (`guidance`), the create path's typed shape refusal
  (`statements[].cause`, `format_version` 3 and later), the invalid-index advisories the diff
  declines to act on (`advisories[]`, `format_version` 15 and later; not collected for a desired
  file that declares row security, so absence there proves nothing), the plan `fingerprint`, and
  `table_exists` all live on the [plan report](plan-report.md) — the dry run's output. The run verdict carries
  the refusal reason as a typed field but its `detail` is display-only prose: an orchestrator
  that wants the typed guidance or cause must obtain the plan report first (dry-run for the
  imperative front door, `diff --json` for the declarative one), then apply, and treat the
  verdict's `detail` as presentation until the verdict carries typed guidance too. The
  imperative dry run can itself end in a refusal verdict instead of a report (an unsupported
  statement kind, or routed steps the executor refuses from their shape alone, such as an
  unnamed index build, a `DETACH PARTITION` from a table with a `DEFAULT` partition, or a
  statement routed to copy-and-swap on a table in a partition or inheritance tree): it exits 2
  and carries no `format_version`
  or `fingerprint`, so branch on the exit code and on `format_version` before reading a
  report. It can also end in the run's failed verdict, exit 1: a `DETACH PARTITION` while
  another partition of the table is detach-pending is reported with `outcome: failed` and
  code `partition-detach-pending`, as the apply reports it, so route on `code` rather than
  treat exit 1 as a connection or usage error. A library host previews the same detach with
  `migrate.AdmitDetachPartition` and then `migrate.PreviewDetachPartition` under the brief
  budget, which returns the `FINALIZE` that finishes a pending detach as the step, or that
  failed verdict. That `FINALIZE` is shown, not run: `executor.RunSequence` refuses a step that
  carries one, so the apply hands back the original `DETACH PARTITION ... CONCURRENTLY`, which
  finishes the pending detach. For a table the copy-and-swap preflight refuses `migrate --desired --dry-run` ends,
  exit 2, in the run's whole-plan refusal result, with the report under `plan`, while
  `diff --json` does not read the route's preflight and prints the report with the
  statement's `execute` disposition; an orchestrator that plans through `diff --json` meets
  the refusal when it applies the plan.
- **A host that runs the CLI reads stdout, not stderr.** Branch on the exit code and the
  verdict or report on stdout (`outcome`, `code`, `cause`, `abandoned`); stderr is for the
  operator, and its wording is not a contract. A failure whose printed detail already holds
  the error prints a stderr line that only names the table and the outcome and points at
  stdout ([cli.md](cli.md#use-the-cli-from-scripts-and-agents)), so a host that shows the operator only
  stderr shows no cause: show the verdict's `detail` instead. For `migrate --desired`, `code`
  and `abandoned` are on the entries of `verdicts[]`, an unproven convergence is
  `convergence.status`, and the text to show is the last entry's `detail` when that entry is
  `failed`, otherwise the result's own `detail`.
- **A rename refusal is an operator decision, not a retry.** `RENAME COLUMN` and `RENAME TO`
  refuse as `not-native-safe-rewrite-required` with class `by-design` and `guidance`
  `expand-contract-column` (a column) or `coordinated-table-rename` (a table). Retrying, or
  waiting for a pg-sprite release, changes nothing: route it to the operator, who either rolls
  the change out as the guidance names or, after coordinating the application deploy, runs
  the rename with `--force SCHEMA.TABLE`. A rewrite-required refusal of class
  `capability-boundary` is the other case: a blocking form the planner cannot rewrite yet.
- **The session that held the table is named, typed.** A step that waited outside the lock
  queue for a reader or writer that never let go ends without requesting its lock, with the
  lock budget's outcome: a refusal (`not-native-safe-budget-exceeded`, `cause:
  lock-budget`) for a statement run as written, or `code: budget-lock-exceeded` for a safer
  sequence's step, a desired-state create whose foreign key waited on the table it
  references (`lock_holder.table` is then the referenced table, not the verdict's `table`),
  or a copy-and-swap cutover. Every such verdict carries `lock_holder`:
  the holder's `pid`, the `table` it held, `held_ns` (how long the step waited, every read
  in that time having found the table held, by that session or by transactions that
  overlapped it, so it can exceed how long `pid` itself held it), `overlapped` (present and
  true when `pid` was not there at the first read, so it is the last of such a chain and
  `held_ns` overstates its own share; absent when `pid` held the table at every read), and, when the connected role can see that session in
  `pg_stat_activity`, its `state`, `application_name`, `transaction_age_ns`, and
  `query_age_ns`; those four are absent otherwise. The query text is never carried, but
  `application_name` is whatever the client set, so escape it like other user text before
  rendering it into markdown or a table cell. Show
  the operator who holds the table from these fields rather than from `detail`, and retry
  the statement once that session's transaction ends (a copy-and-swap run resumes from its
  checkpoint row). Every other verdict omits `lock_holder`. A Go adapter can read the same
  session from the returned `*executor.LingeringHolderError` with `errors.As`; a wrapper of
  `--json`, which has no error to match, reads `lock_holder`. `budget-lock-exceeded` is also
  the code when the server's `lock_timeout` cancelled the lock request, and then no session
  was seen and `lock_holder` is absent, so check for it before reading it. A table lock held
  by another pg-sprite session (another run, a discard, a partitioned build, or a row
  security change) is a different holder: it is carried by the returned
  `*dbconn.TableLockHeldError` (`Holder`) and in `detail`, not by `lock_holder`.
- **Data loss needs the operator's acknowledgement, passed through.** `migrate.Run` refuses a
  statement that drops a column, a constraint, or a `NOT NULL` with
  `destructive-change`, class `by-design`, unless `Options.AllowDestructive` names the
  resolved schema-qualified table (RF-10) — the same acknowledgement the CLI takes as
  `--allow-destructive SCHEMA.TABLE`. SchemaBot already asks for this decision: map its
  unsafe acknowledgement (`--allow-unsafe` on a plan whose change `IsUnsafe` for data loss)
  to `Options.AllowDestructive` for that statement's table, and never set it for a change
  the operator did not acknowledge. The refusal maps to `engine.ExecutionModeBlocked` until
  then; on `migrate --alter` the reason always means the acknowledgement would lift it, and
  a statement that drops a column and adds it back carries `guidance`
  `alter-column-type-in-place`, the in-place retype that keeps the values. A mismatched
  acknowledgement is `migrate.ErrAllowDestructiveMismatch` with a zero verdict and nothing
  executed. An acknowledged run's verdict carries `allowed_destructive: true`, the
  machine-readable audit record to store beside the operator's consent. The acknowledgement
  covers only the loss: a statement that also needs `Force` still needs it, and a `DROP INDEX`
  run with `Options.AcceptBlocking` needs both, each naming the index's owning table; its
  refusal carries `index_usage` (the writer's `idx_scan`, summed over the leaf indexes of a
  partitioned index with `partitions` counting them, `stats_reset`, `last_idx_scan`,
  uniqueness, `track_counts`, `track_counts_off_by_setting`; times in UTC) to show the
  operator before asking for that consent. If that read fails, `Run` returns the error with a
  zero verdict and nothing executed rather than the refusal: route it as a retryable
  failure, like a connection fault, not as a refusal.
  `RunDesired` rejects it ([below](#rundesired-takes-no-acknowledgement)); a declarative
  drop the operator approves runs through `DesiredRequest.AllowDestructive`, which needs the
  fingerprint of the plan the operator reviewed ([below](#reviewed-desired-drop)).
- **A restart acknowledgement on a statement that does not route to copy-and-swap is never
  retried as is.** It names the statement's table, so it is not a wrong-table acknowledgement,
  but there is nothing to start over: `Run`, and the dry run's
  `migrate.CheckCopySwapAcknowledgements`, return an error wrapping
  `migrate.ErrRestartRouteMismatch` with a zero verdict and nothing executed. Branch on it with
  `errors.Is`; drop the acknowledgement, or submit a statement copy-and-swap executes.
- **A wrong-table acknowledgement is never retried as is.** Each acknowledgement `Run`
  takes must name a schema-qualified table — the resolved target, or for `AcceptBlocking` the
  table the statement locks — and one that names any other table is
  a usage error with a zero verdict and nothing executed, carrying its own sentinel:
  `ErrForceMismatch`, `ErrAcceptBlockingMismatch`, `ErrAllowDestructiveMismatch`,
  `ErrRestartMismatch`, `ErrBlockWritesMismatch`, `ErrAcceptDefaultWriteWindowMismatch`. Branch on them with `errors.Is`, not on the
  message; a retry with the same input fails the same way. Each is a
  `*migrate.AcknowledgementMismatchError`, so one `errors.As` answers whether the error is
  any wrong-table acknowledgement, and its fields carry what to show: `Acknowledgement`
  (the name as `migrate.Acknowledgements()` spells it, such as `force`), `Table` (the table
  the acknowledgement must name), `Given` (the value it carried), and for `AcceptBlocking`
  `LockingStatement` (the kind of the statement whose lock was acknowledged). `Table` is the
  engine's flat `SCHEMA.TABLE` spelling: an unquoted name folded to lower case, a quoted one
  kept as written, no quoting added. It is exactly what the operator must type, but it cannot be
  split back into schema and table, and it is empty for a statement that names no table. The
  error unwraps to its own sentinel and no other. Read it as the engine returns it; a value an
  adapter builds in its own tests behaves the same only with `Acknowledgement` spelled as
  `migrate.Acknowledgements()` returns it. Where the table came from decides
  the action. An acknowledgement the operator typed goes back to the operator, with the
  message, which carries the resolved table and the one given. One the adapter filled in from
  its own plan means the plan and the live schema disagree — a renamed table, a different
  `search_path`, a stale plan — so plan again against the live schema, and treat a mismatch
  that survives the new plan as an adapter defect, not as operator input. `Run` reports the
  first mismatch only. It checks `Force`, `CopySwap.Restart`, `CopySwap.BlockWrites`, and
  `AllowDestructive`, and `AcceptDefaultWriteWindow`, in that order, before anything runs; `AcceptBlocking` is checked later,
  once the statement has been refused and the table it locks has been read, and
  `AllowDestructive` again against that table.
- <a id="rundesired-takes-no-acknowledgement"></a>**`RunDesired` takes no acknowledgement in `Options`.** Each of `Force`, `AcceptBlocking`,
  `AllowDestructive`, `CopySwap.Restart`, `CopySwap.BlockWrites`, and `AcceptDefaultWriteWindow` accepts a loss for one
  statement the operator wrote, and a desired-state run executes statements the plan derived.
  Setting one returns its own sentinel before any database work, and setting several returns
  the first one's, in this order: `ErrForceNotSupported`, `ErrAcceptBlockingNotSupported`,
  `ErrAllowDestructiveNotSupported`, `ErrRestartNotSupported`, `ErrBlockWritesNotSupported`,
  `ErrAcceptDefaultWriteWindowNotSupported`.
  A `BlockWrites` value would let the derived plan, not the operator, decide how many fenced
  copies take the table offline. An adapter that reuses one
  `Options` value for both front doors passes `RunDesired` `opts.WithoutAcknowledgements()`:
  a copy with every acknowledgement cleared and every other field kept, drawn from the same
  list `RunDesired` rejects from, so an acknowledgement added in a later release is cleared
  without an adapter change. The view clears acknowledgements without reporting that one was
  set, and does not carry an operator's consent across doors: an adapter calls
  `opts.Acknowledgements()` before taking the view, which names, in the order above, every
  acknowledgement `opts` carries and so every one the view sets aside, and runs a statement
  the operator approved through `Run`. `migrate.Acknowledgements()` names every
  acknowledgement the engine takes — `force`, `accept-blocking`, `allow-destructive`,
  `restart`, `block-writes`, `accept-default-write-window`, each also the `migrate` command's flag for it — so an adapter
  that maps its own approval switches onto them can assert in its tests that every one is
  reachable, and learns of one added in a later release. The names are the CLI's flag names,
  so renaming a flag changes them; before v1 there is no compatibility promise. Both return a
  fresh slice, and a policy carrying no acknowledgement returns nil, which `encoding/json`
  writes as `null`. The
  desired-state door's own refusals still apply to the view, so a destructive plan is still
  refused whole.
- <a id="reviewed-desired-drop"></a>**A reviewed desired drop is a pinned plan and a named
  table.** A desired plan that drops a column, a constraint, an index, or a `NOT NULL` is
  refused whole with `destructive-change`, class `by-design`, and nothing runs, unless the
  request carries both `DesiredRequest.ExpectedFingerprint`, the `plan.Report` fingerprint of
  the plan the operator reviewed, and `DesiredRequest.AllowDestructive`, the desired file's
  resolved schema-qualified table. A preview that has been through `plan.RefuseDestructive`,
  as the CLI's dry-run JSON has, carries a `Fingerprint` that covers the refused plan and
  cannot be pinned: pin its `PinnableFingerprint` (`pinnable_fingerprint`) instead. The acknowledgement is not the `Options` field, which
  `RunDesired` still rejects. `AllowDestructive` without `ExpectedFingerprint` is
  `migrate.ErrAllowDestructiveNeedsFingerprint` before any database work, and one naming
  another table is `migrate.ErrAllowDestructiveMismatch` before any statement runs, even
  when the plan drops nothing. A plan whose fingerprint differs from the pin is refused as
  `plan-fingerprint-mismatch` with nothing executed. A pinned plan that drops something and
  also routes a statement to copy-and-swap is refused whole with `destructive-change`, since
  the drop would commit before copy-and-swap is checked against the changed table; make the
  drop and the other change in two plans. Each destructive statement then runs
  under the acknowledgement as it does through `Run` (RF-10), so its verdict carries
  `allowed_destructive: true`, and a desired index drop runs as `DROP INDEX CONCURRENTLY`
  and never holds the table's lock, refusing, dropping nothing, if the index no longer has
  the definition the plan carried. A column, constraint, or `NOT NULL` drop is held to the
  definition its plan carried the same way (`dropped-object-drift`), and a column drop is also
  refused when the column has an index, constraint, or sequence the plan did not list as
  dropped with it, or when a publication's column list or row filter now names it (`*executor.PublishedColumnError`, which names the publications; a column drop with no plan meets this check too); the fingerprint covers each of those definitions and dependents. On a
  partitioned table a column or constraint drop runs and removes it from every partition; a
  column drop fails with `dropped-column-partition-key` when the column is in a partition key
  at any level, a partitioned table with no partitions included, with
  `dropped-column-partition-dependent` when a partition carries an object of its own on the
  column that the plan, which lists only the parent's dependents, did not review, and with
  `partition-detach-pending` when a partition's `DETACH PARTITION ... CONCURRENTLY` did not
  finish, since PostgreSQL leaves that partition out of the drop. A `NOT NULL` drop on a
  partitioned table, and any column, constraint, or `NOT NULL` drop on a table with
  inheritance children, fails with `dropped-object-has-descendants`. All of these are
  permanent: nothing was dropped, and the operator changes the table before re-planning.
  Route on the code: the message names at most five objects and counts the rest. A column
  drop on a partitioned table takes `ACCESS EXCLUSIVE` on the parent and every partition
  under it for the drop's transaction, under the same lock budget as any drop, so one busy
  partition fails it with `budget-lock-exceeded`, nothing dropped, and the retry is the usual
  lock-budget retry in a quieter window. A foreign-table partition loses the column from its
  local definition only; the remote table is not changed. The plan runs in its order, which drops before adds, and statements that
  already committed stay committed if a later one fails. Map SchemaBot's unsafe
  acknowledgement to `AllowDestructive` only together with the fingerprint of the plan it
  showed. `RunDesiredWithRowSecurity` takes the same two fields for a change to the table
  definition; a policy a row security file no longer lists is dropped by the atomic row
  security change without them.
- <a id="desired-blocking-index-drop"></a>**A partitioned table's index drop is a reviewed
  plan, a named table, and an accepted lock.** PostgreSQL has no concurrent drop for an index
  of a partitioned table, so the plan keeps that `drop-index` statement refused
  (`unsupported-partitioned-parent`, class `by-design`, `blocking_passthrough_eligible: true`)
  and carries the plain `DROP INDEX` as its `exec_sql` with `execution: blocking-index-drop`
  (`format_version` 24 and later), which the fingerprint covers. `RunDesired` admits it only
  when `DesiredRequest.AcceptBlocking` names the desired table beside the pin and
  `AllowDestructive`, and the run's brief budget has a statement timeout longer than its lock
  timeout; otherwise the plan is refused whole with `destructive-change`, as it was before the
  field existed, and the detail names the fields. `AcceptBlocking` without the pin or
  `AllowDestructive` is `migrate.ErrAcceptBlockingNeedsReviewedDrop` before any database work,
  and one naming another table is `migrate.ErrAcceptBlockingMismatch`. The drop runs in one
  engine-owned transaction: the parent's `ACCESS EXCLUSIVE` lock (which reaches every
  partition) under `lock_timeout`, a refusal with cause `lock-budget` and nothing dropped when
  it runs out; the index read again (`dropped-index-drift` if it changed); the drop under
  `statement_timeout`; and a read-back that every partition's index went with it. Its verdict
  is `executed-without-online-safety` with the lifted refusal, and a converged run that
  committed it ends `executed-without-online-safety` as a whole (the CLI exits 3). SchemaBot
  does not set the field: like `Options.AcceptBlocking`, it is an operator's acceptance of
  blocking, which [the passthrough design](lock-budgeted-passthrough.md#orchestrator-exposure)
  keeps out of an author's reach. The exception is an invalid index of a partitioned table, the
  leftover of a partitioned index build that did not finish: its drop carries
  `execution: unfinished-partitioned-index-drop` (`format_version` 50 and later) with the
  `execute` disposition, and `RunDesired` runs it under the pin and `AllowDestructive` alone,
  once it has proven no build of it is running
  ([partitioned index build](partitioned-index-build-design.md#rolling-back-an-unfinished-build)).
  `Run` takes the same drop for the plain `DROP INDEX` of such an index under
  `AllowDestructive` and `Options.Connection`, which `GateWithCatalog` lets through
  (`RunsUnfinishedPartitionedIndexDrop`), and `PlanUnfinishedPartitionedIndexDrop` is its
  dry run.
- **Plan-time verdicts are advisory; the executor re-resolves.** The stored verdict exists so
  operators learn about engine limitations at plan time, but it is estimate-based and stale by
  apply time. SchemaBot's own engines re-evaluate the refusal/policy predicate per statement
  at apply time, and the adoption contract requires the same of any adopting engine:
  pg-sprite's `Apply` must re-resolve the routing decision at execution time and act on that
  fresh decision — never treat the stored plan-time verdict as execution authority. This is
  [OC-4](invariants.md#oc-4--toctou-discipline-on-all-async-state) applied to the verdict.
- **A failed validation's finder needs the recorded parent schema.** A `VALIDATE CONSTRAINT`
  names only its constraint, so an adapter that lists the rows a failed validation breaks
  passes `Validates.Def` to `statement.StepRowCheck`, and `Validates.ParentSchema` as
  `RowTable.ParentSchema`. The definition names a foreign key's parent unqualified whether it
  lives in the table's schema or in public, and without the recorded schema the row check
  names the parent but gives no finder for a table outside public.
- **A statement that names only an index or a constraint needs the entry point that re-checks
  it.** An adapter that runs planned statements through the executor directly, rather than
  through `migrate.RunDesired`, picks the entry point the way `migrate` does: a plan statement
  (`plan.Statement`, carried over from `schemadiff.Change`) of a single step with `Adopts` set
  runs through `executor.ExecuteNativeAdoptingWithProgress` with that `IndexAdoption`, one with `Validates`
  set through `executor.ExecuteNativeValidatingWithProgress` with that `ConstraintValidation`,
  a statement whose `statement.Kind` is `KindRenameIndex` through
  `executor.ExecuteIndexRenameWithProgress`, preflighted against the table that owns the index,
  and a statement with `Drops` set and a column, constraint, or NOT NULL kind through
  `executor.RunSequenceDropping` with that `DroppedObject`; a `Drops` of kind
  `index` is a `DROP INDEX` that runs through `executor.ExecuteDropIndexConcurrently` with the
  definition. A new primary key or unique constraint that runs as a concurrent build and then
  `ADD CONSTRAINT ... USING INDEX` carries `Adopts` for its attach step, naming the index its
  build leaves: an adapter that runs the steps on their own runs the attach through
  `executor.ExecuteNativeAdoptingWithProgress`, so it never takes over an index put under that
  name between the two steps. A `SET NOT NULL` that runs as the online helper-constraint sequence carries
  `Validates` for its validation step and `DropsHelper` for the step that drops the helper: an
  adapter that runs the steps on their own runs that drop through
  `executor.RunSequenceDropping` with `DropsHelper`. `DropsHelper` is the helper as it stands
  once validated, so a helper a failed validation left `NOT VALID` refuses the drop as
  `dropped-object-drift`; fix the rows and resume at the validation step, after which the drop
  matches. The statement stays non-destructive, since the helper is the plan's own. A run that
  stopped before `SET NOT NULL`, cancelled or out of retries, leaves the helper on the table; the
  next plan of the same file finds it under its name with the helper's exact definition, plans no
  drop of it, and starts the sequence at its validation. A run that stopped after `SET NOT NULL`,
  because the helper's drop ran out of retries, leaves a column already `NOT NULL`; the next plan
  carries the helper's drop as a destructive drop, which removes nothing the column does not
  already enforce. A cancel that backs the change out instead calls
  `diffplan.LeftoverNotNullHelpers` for each table and drops, through `executor.RunSequenceDropping`
  with that record, each returned helper the cancelled run added: the `Validates` constraint of a
  statement it ran. A check a user wrote with the helper's exact name and definition is returned
  too, and is not the run's to drop. Until it is dropped, the helper rejects NULL writes. Each re-reads the index, constraint,
  column, or NOT NULL under the
  lock it runs with (the dropping session, for an index) and refuses with `adopted-index-drift`,
  `validated-constraint-drift`, `renamed-index-drift`, `dropped-object-drift`, or
  `dropped-index-drift` when it changed after planning. A change between `timestamp` and
  `timestamptz` planned to relabel reads the session's `TimeZone` inside its own transaction and
  refuses with `time-zone-drift` when it is no longer UTC; when it is, it pins it there for the
  statement. An index drop whose name was taken by a
  different index between its check and the drop reports `dropped-index-replaced` (permanent):
  unlike the drift refusals, an unreviewed index was dropped, and the error names it so the
  operator can check and recreate it. The drop of a changed index's old definition carries
  `Replacement`, the index the plan built under the temporary name and its definition; an adapter
  passes it to `ExecuteReplacedIndexDropConcurrently`, which also refuses, dropping nothing, with
  `replacement-index-drift` when that index is gone, invalid, or no longer has that definition.
  A drop that carries `ReplacedBy` never runs without its `Replacement`: the migrate path refuses
  one as an invariant violation, and an adapter that stores plans persists `Replacement` itself.
  `ExecuteNativeWithProgress` carries no
  planned definition and runs an adoption, validation, or drop unchecked, and refuses an index
  rename under ST-7, since the statement names no table. `Adopts`, `Validates`,
  `Replacement`, `DropsHelper`, `RefusalCause`, and a column drop's typed `Drops.DependentObjects` stay out of the plan's JSON, so an adapter that stores plans between plan and apply persists them itself
  or derives the plan again at apply time. `Drops` is in the JSON, covered by the plan's
  fingerprint, so a stored plan carries it. `RefusalCause` also reaches the `RunDesired`
  verdict: a `declarative-foreign-key` refusal carries `cause` `changed-foreign-key` (declare
  the changed key under a new name), `column-first-foreign-key` (apply the column change on its
  own first, then the foreign key change), or `undeclarable-foreign-key` (drop it with
  `migrate --alter`). Route on `DesiredResult.Cause`, not on the detail.
- **Partition ordering.** SchemaBot partitions the ALTER phase and fixes the execution order:
  all direct-routed statements run first, then all engine-driven ones, regardless of their
  relative order in the plan — and a statement in one partition that depends on one in the
  other fails the apply (fail closed, never reorder to satisfy a dependency). pg-sprite's
  router must mirror that ordering or explicitly document its own.
- **Transactional DDL is a PostgreSQL advantage here.** The MySQL executor keeps no durable
  record of completed direct statements, so a resume/retry of a failed apply can re-execute
  one — a contract question every adopting engine inherits. On PostgreSQL the answer is
  cleaner: run the direct statement inside a transaction, and a failed apply leaves nothing
  behind — the only residual ambiguity is the commit boundary on a dropped connection, which
  [LK-4](invariants.md#lk-4--an-ambiguous-cutover-outcome-is-resolved-by-inspection-never-assumed)
  already resolves by catalog inspection.
- **Consent copy is engine-keyed, and PostgreSQL's must not inherit MySQL's revertibility
  framing.** SchemaBot pins a disclosure to its consent comment whose wording is selected per
  database type; unregistered engines get a conservative engine-neutral fallback: "each table
  is unavailable while its statement runs" + "not revertible". For PostgreSQL the availability
  half is exactly right (`ACCESS EXCLUSIVE` blocks reads and writes), but the blanket "not
  revertible" is conservatively wrong for the **failure** case: PostgreSQL DDL is
  transactional, so a failed or cancelled direct statement rolls back cleanly. When the
  PostgreSQL consent copy is registered, the outcome sentence should split — *if it fails it
  rolls back cleanly; if it succeeds it is not revertible* — so the transactional-DDL
  advantage is visible in the disclosure rather than flattened into MySQL's indeterminacy.
  MySQL-only semantics ("revertible via rollback", "reads still work") must never leak into
  the shared fallback.

### Holding the application's own schema lock

An application that serializes its schema changes on one bigint advisory key hands it to
`migrate.Run` or `migrate.RunDesired` as `Options.RunLock` (`Key`, `Wait`, and an optional
`Keepalive`), with `Options.Connection` set, rather than holding the key on a connection
of the adapter's own: if that connection dropped, the run would go on unprotected. The
engine holds the key exclusively on a dedicated session for the whole call
([LK-6](invariants.md#lk-6--a-caller-named-run-lock-is-held-for-the-whole-run-or-the-run-stops)).
Release the application's own hold on the key before the call: that session is a holder
like any other, so the run waits out `Wait` and is refused as `run-lock-held` naming the
application itself. Route the outcomes this way:

| Outcome | Adapter action |
| --- | --- |
| `run-lock-held` refusal (class `environmental`, exit 2) | **Retry later**: other sessions held the key, exclusively or shared, for the whole `Wait`; `run_lock_holders` (`Verdict.RunLockHolders`, `DesiredResult.RunLockHolders`) names each `pid`, `application_name`, and `mode`. Nothing was planned or executed |
| An error matching `dbconn.ErrRunLockLost` (and `dbconn.ErrInvariantViolation`) | **Stop and investigate**: the key was lost, or not shown held at release, while the run held it. The statement in flight was cancelled and the run stopped before its next statement; statements that committed before stay, and an executed outcome is reported failed (`code: invariant-violation` on an imperative verdict). Find why the session ended before running again |
| An error matching `dbconn.ErrRunLockUnconfirmed` | **Fix the role**: the pool's role sees the key granted to the lock session's PID but cannot read when that backend started, so it cannot tell the session from a backend of the same PID on another server, and the run stops rather than assume the hold. Connect the pool and the lock session as the same role, or grant the pool's role `pg_read_all_stats` |
| An error matching `dbconn.ErrInvariantViolation` but not `dbconn.ErrRunLockLost`, before anything was planned | **Fix the wiring**: the lock session and the pool reached different databases or servers, so the pool never saw the key held by the run's session. Point both at the same database |

## Stopping, resuming, and starting over

A copy-and-swap run is one process holding one table lock session, and its whole lifecycle
is driven by running the same statement again. The same four operator verbs apply at the
CLI and through `migrate.Run`, a fifth, discarding a stopped change, applies at the CLI and
through `Runner.Discard`, and the Runner performs one more on its own; an orchestrator's
`Stop`/`Cancel` map onto them without any cross-process control channel.

| Operator need | What to do | What pg-sprite does |
| --- | --- | --- |
| **Start** a change | `pg-sprite migrate --url … --alter 'ALTER TABLE s.t …'` (with `--copy-and-swap` to open the preview route and `--free-disk`, and `--block-writes SCHEMA.TABLE` to take the table offline for writes instead of streaming them) | Routes the statement; on the copy-and-swap backend it takes the table's lock session, writes the checkpoint row, builds and fills the shadow, verifies, swaps, and prints one verdict |
| **Stop** a running change | Send `SIGINT` (Ctrl-C) or `SIGTERM` once; a library caller cancels the context it handed `migrate.Run`, best with a cause of its own (`context.WithCancelCause`), which the returned error carries beside `context.Canceled` | The run's context is cancelled and the run unwinds through its own stop path: a copy in flight saves the watermark its committed chunks reached, the table lock session is released, the row stays at its last save with the run's hold on the source — the write fence of a run that blocked writes, or the replication slot of a live run, which retains WAL until the run is finished or discarded — and the verdict is `failed` with `code: cancelled-by-caller` (exit 1). A second `SIGINT`/`SIGTERM` ends the process at once with exit 130, before the stop path completes; the row then records whatever the last save landed, and the lock session is released by the server when its connection drops |
| **Resume** a stopped change | Run the same statement again — with `--copy-and-swap` (`CopySwap.Enabled`), since the resume is a copy-and-swap run too — and the same `--block-writes SCHEMA.TABLE` if the stopped run blocked writes. A library caller whose own call was cancelled makes the same `migrate.Run` call at once: the cancelled call let go of its slot before it returned. A host that starts after the previous one died meets the slot held until the server ends the lost walsender, within `wal_sender_timeout` or, where that is `0`, only once the connection is found dead, and is refused as `resume-slot-held` until then, so it retries as the refusal row below says; the [immediate-resume load proof](testing.md#resuming-at-once-while-the-slot-is-held) is a worked example. A caller resumes after a `stream-behind` stop with a higher `CopySwap.SlotLagCeilingBytes`, since a resume whose slot already holds more unconfirmed WAL than the ceiling is refused as `resume-slot-backlog`; a shorter `CopySwap.CheckpointInterval` puts the copy's last save closer to where it stopped. The [library load proof](testing.md#the-library-load-proof) is a worked example of a host that stops and resumes a live run this way, and the [kill load proof](testing.md#the-kill-load-proof) one of the binary killed with SIGKILL mid-copy and mid-verify and run again | The checkpoint row says where to continue: a stopped copy continues from its watermark, a run past its copy verifies again, a `cutover` row is answered by the catalog (a committed swap finishes from the old-table drop; a rolled-back swap goes back through verify and gate). Unless the slot was lost, a stopped run copies nothing twice, since its copy saves where it landed as it stops. A hard kill (SIGKILL, an out-of-memory kill, a lost node) saves nothing more, so the copy resumes from the last periodic save and up to one `CheckpointInterval` of copying is redone; a kill before the copy's first save, made once its first chunk lands, restarts the copy from the first key over the same shadow. A live run whose slot is gone or the server reports lost, or whose row is still in `reconciling` from a reconcile that stopped partway, is reconciled first, with no flag: a new slot, a comparison of every chunk below the watermark against the source, and a recopy of those that differ ([ST-4](invariants.md#st-4--slot-loss-is-a-modeled-state-transition-not-a-crash)); the run then continues as above, and `Result.Reconciled` reports it ([What `Runner.Run` returns](#what-runnerrun-returns)). The same statement resumes through copy-and-swap whatever it would route to against the table's shape by then — a run stopped after its swap committed has already put the statement's shape live, where a drop of the column it dropped would otherwise run natively and fail — and it still needs `--allow-destructive` if it drops something. A different statement on the same table is refused before it runs, whatever it routes to (`copy-and-swap-refused`, cause `copy-and-swap-run-stopped`; the `Runner` called directly refuses it as `resume-row-mismatch`), unless `--restart` names the table ([below](#a-stopped-run-holds-its-table)). A stopped run that blocked writes resumes only with the acknowledgement, and a stopped live run only without it; a run of the other kind is refused (`resume-mode-mismatch`), by `migrate.Run` before the route's preflight, so on a server without logical decoding a stopped blocked-writes run is still answered with its way out, and leaves the stopped run's hold as it is |
| **Start over** — discard a stopped change and run it from the beginning | Run the same statement, with `--copy-and-swap` (`CopySwap.Enabled`) and `--restart SCHEMA.TABLE`, where the value names the resolved target exactly | Under the run's own table lock session, discards what the stopped run left in the order a later restart could meet idempotently — the shadow, then the hold on the source (`DropWriteFence` for a blocked-writes row, `decode.DropSlot` for a live row), then the checkpoint row — and runs the change fresh. A leftover shadow that no row records is discarded the same way. The decision is written to the audit log before anything is discarded |
| **Discard** a stopped change without running it | `pg-sprite discard SCHEMA.TABLE`, naming the table as `--restart` does; a library caller calls `schemachange.Runner.DiscardByName` ([below](#discarding-without-running-the-change)) | Under the table's lock, refused at once while a run holds it, drops what the stopped run left in the restart's order — the shadow, the hold on the source, then the checkpoint row — and runs nothing. A run whose swap committed is refused, since the change is live. The decision is written to the audit log before anything is dropped |
| **Abandon** a change the data refuses | Nothing — the Runner does it | A run whose fill or swap stops on a data fault (a `*pgconn.PgError` in SQLSTATE class `22` or `23` that names no `pg_catalog` relation: a value the new type will not hold, a constraint the copied rows break; a catalog violation, such as another session committing the same name first, is resumed instead) would stop the same way on every resume, so the Runner discards it the way `--restart` would — shadow, hold on the source, checkpoint row — under the lock session it still holds, and returns `*schemachange.AbandonedError` wrapping the server's error. The verdict is `failed` with `code: data-fault` and `abandoned: true`, and nothing is left on the source. Correct the data or the statement, then run it again; the run starts from the beginning |

**When to start over rather than resume.** Most stops resume: a cancellation, a lost lock
session, a rolled-back swap, a slot past its lag ceiling, an unsettled hot chunk. A data
fault is abandoned by the Runner itself, so there is nothing to resume or to start over: the
next run of the corrected statement is a fresh run. Two stops hold the source and do not
resume, and the `failed` verdict's `detail` says so: a divergence
(`*checksum.DivergenceError`) — the shadow differs from the source and every resume reads the
same shadow and stops the same way — and a data fault whose abandon itself failed (the detail
says the run "could not be abandoned" and names the discard error). For both, correct the
data or the statement, then run it with `--restart`; the corrected run builds its shadow from
the source as it now is. An adapter tells these two copy-and-swap data-fault outcomes apart by
the verdict's `abandoned` field, not by the detail's wording. Other builds also stop with
`code: data-fault`, so route every such verdict on its typed fields, in this order:

1. `abandoned: true` — the copy-and-swap run was discarded: correct the data or the
   statement, then rerun as written.
2. `partitioned_index_fault` present — a partitioned table's index build or key build
   (`ADD PRIMARY KEY` or `ADD UNIQUE`) stopped on one partition's rows (duplicate values
   under a unique index, or an index expression raising on a row). It is not a
   copy-and-swap run: there is no run to restart, and `--restart`
   is never the remedy. `partitioned_index_fault.index` is the partition's index the rows
   broke and `partition` the partition it sits on, each schema-qualified with every
   identifier quoted, in the partition's own schema: the index as `DROP INDEX
   CONCURRENTLY` takes it, and the partition the same way. A unique build cannot keep what
   it built, since PostgreSQL copies the parent's index onto every partition created later
   as a valid unique index that refuses duplicate keys, so it removes the parent's index,
   the partition indexes attached to it, and the failed build's invalid index before it
   returns: `unwound: true` says nothing remains, and the rerun once the rows are corrected
   builds the index from the beginning. With `unwound: false` and `remaining` set, the
   removal could not finish (a lock not granted within `lock_timeout`, or an index the build
   adopted from a partition attached under the parent's); `remaining` lists the indexes
   still in place, each quoted the same way, and while a partitioned one among them stays,
   every partition created under the table gets a copy of it, so rerun soon. A build that
   is not unique keeps the parent's invalid index and the partition indexes built before
   the stop (`unwound: false`, no `remaining`). A key build gives the parent its
   constraint only in its last step, so it leaves nothing on the parent for a partition
   created later to inherit and removes nothing: the partitions that got the key before
   the stop keep their constraints, and the failed build's invalid index stays on
   `partition` with no constraint (`unwound: false`, no `remaining`). Since those two
   faults look alike otherwise, a key build's says `build: "key"`; an index build's has no
   `build`, and neither does a key build's from an engine older than the field, so route
   such a verdict by the statement it ran. The action is the same for both builds. With `resumable: true` the run proved the
   failed build's index its own: correct the partition's rows, then run the same statement
   again; the rerun drops whatever of that index is left, builds it again, and resumes from
   what remains, and a later partition whose rows also break the index stops it the same
   way, with that partition in the field. With `resumable: false` the run could not prove
   the index its own, so `partition` is absent: inspect the index before any removal
   ([runbook](invalid-index-recovery.md#a-build-that-failed-on-its-rows-data-fault)), then
   correct the rows and rerun.
3. `failed_step` present — a native-path step failed on the rows. It is not a copy-and-swap
   run: there is no run to restart, and `--restart` does not apply. Fix the data, then rerun.
   For a concurrent index build (duplicate values under a unique index), the build's own
   invalid index is the leftover to drop once the rows are corrected
   ([runbook](invalid-index-recovery.md#a-build-that-failed-on-its-rows-data-fault)). For any
   other step — `SET NOT NULL` whose `VALIDATE CONSTRAINT` meets null rows, a `CHECK` or
   foreign key whose validation meets rows that break it, or raises on a row (`22012`,
   `22P02`) — `sqlstate` carries the server's code (`23514`, `23503`), `failed_step` and `failed_step_sql` name the step, and
   `executed_sql` lists the steps before it, which stay committed; the rerun follows the
   planner sequence's partial-failure contract
   ([the committed prefix](execution-model.md#the-committed-prefix)): a `SET NOT NULL` runs
   again as written and takes up the `CHECK` its earlier run left, while an `ADD CONSTRAINT`
   whose `NOT VALID` step committed is finished by running `failed_step_sql`, since the
   original statement now meets the existing constraint. The code is permanent, so an adapter
   that retries every code that is not permanent never retries it against the same rows.
   For a `DETACH PARTITION` that a foreign key stops (`23503`), the rows to delete are in
   the referencing table the server error names, not in the table the statement alters.
4. `forced: true` with none of the above — a forced single attempt that failed on the rows.
   It ran as one statement, so nothing of it committed and it has no `failed_step`. Correct
   the rows, then run the same statement again.
5. None of them — the verdict does not say which route ran, so take it from the statement
   the adapter ran. A copy-and-swap run whose abandon did not finish says so in its `detail`
   (the run "could not be abandoned"): correct the data or the statement, then rerun with
   `--restart`. A partitioned table's foreign key build or partition attach routes as its
   own outcome table above says, and neither is restarted. Any other
   unmarked data fault, such as one from an engine older than these fields, goes to an
   operator with its `detail`; do not restart it.

On `RunDesired` the fields are on the failed entry of `DesiredResult.Verdicts`, not on the
aggregate. An engine from before `abandoned` existed abandons the same way but never writes
it, and one from before `partitioned_index_fault` existed names the partition and its index
only in the detail, so an adapter that reads CLI output from binaries of mixed age keeps
reading the detail for those. An engine from before the key build carried
`partitioned_index_fault` writes its data fault with none of these fields and a detail that
names no partition: route it by the statement the adapter ran, as the key build's outcome
table says (correct the rows, then run the same statement again, never `--restart`).

**What a restart will not discard.** A `cutover` row whose swap the catalog shows committed
is refused with `restart-swap-committed` and left as found: the shadow already bears the
source's name, so there is nothing to start over. Run the statement without `--restart` to
finish — the run drops the slot of a live run, drops or keeps the retained source, and writes
the row `done`.

<a id="a-stopped-run-holds-its-table"></a>**A stopped run holds its table.** While a
copy-and-swap run's checkpoint row stands short of `done`, `migrate.Run` reads it before
routing any statement on the table, without the table's lock. Its own statement, compared as
parsed, goes back to copy-and-swap and the `Runner` decides the resume under the lock, as
above; `--force` does not send it native and is not reported in the verdict, since the
change already has a shadow and a native attempt would leave it behind. Any other statement
on the table, an index rename and a blocking index statement under `--accept-blocking`
included, is refused with
`copy-and-swap-refused`, class `environmental`, cause `copy-and-swap-run-stopped`, and
nothing executes; the `detail` names the stopped statement and its phase, the `--block-writes`
acknowledgement its finish needs when the stopped run blocked writes, and, before the swap,
`pg-sprite discard`. `writes_blocked` is `true` only when the catalog shows that run's write
fence standing (`schemachange.WriteFenceStands`, read without the lock); a row whose table was
dropped and created again, or whose fence was dropped or disabled by hand, reports `false`, and
the `detail` says the checkpoint row remains but the table takes writes. A host's own status
reader picks between the two exported reads by the question it asks:
`schemachange.WriteFencePresent` says a trigger of the fence's name is on the table, which is
what a discard takes off and `pg-sprite status` reports as `write_fence`, and
`schemachange.WriteFenceStands` says that trigger refuses application writes, which is what
`writes_blocked` reports and `pg-sprite status` reports as `write_fence_standing`, read on the
retained source too for a `cutover` row as `writes_blocked` reads it. `WriteFenceStands`
resolves the table by name, so for a role without `USAGE` on its schema it returns the
server's permission error rather than an answer: handle the error, never read its `false`;
`pg-sprite status` reports that case as `write_fence_standing` `null`. The desired-state
changes that run outside `Run` are refused the same way before they touch the table: a
reviewed plan's `DROP INDEX CONCURRENTLY`, and a row security file's change, which runs in one
transaction through `migrate.RunRowSecurity` (`migrate.RunReviewedRowSecurity` for a reviewed
sequence, `migrate.RunReviewedCreateWithRowSecurity` for a reviewed create of an absent table),
as `migrate --desired` runs it. Either would change the source under the run: a
dropped index or an added policy makes the source differ from the shape the run recorded, and
the resume or the cutover gate then refuses it. A library caller sends a row security change
through one of the three migrate doors rather than the executors (`executor.ExecuteRowSecurity`,
`executor.ExecuteReviewedRowSecurity`, `executor.ExecuteDesiredRowSecurity`,
`executor.ExecuteReviewedCreateWithRowSecurity`, and `executor.ExecuteCreateWithRowSecurity`,
which creates from proofs the caller minted), which read no
checkpoint row: the migrate door takes the table's lock first, the lock a copy-and-swap run
holds for its whole life, and reads the row under it, so no run can start between the check and
the change's commit. A held lock is never waited for: the door ends at once in a failed verdict
(`table-lock-held`) with an error matching `*dbconn.TableLockHeldError` naming the holder, as
`migrate.Run` reports a copy-and-swap run that finds the lock held, and nothing executes. The
lock is keyed on the table's name, so a create takes it before the table exists, and a
checkpoint row a stopped run left for the name, its table since dropped outside pg-sprite,
refuses the create the same way. The
lock is taken on a session opened from `Options.Connection`, wired as for a partitioned index
build ([above](#wiring-the-build-through-migraterun-and-migraterundesired)); the session is
outside the pool, so a pool of one connection is enough, and it reads its own start from
`pg_stat_activity`, so a connection that sets a role other than its login role needs that role
to hold `pg_read_all_stats`, as a copy-and-swap run does. Without it the door ends in a failed
verdict coded `table-lock-unconfirmed`, with an error matching `dbconn.ErrSessionStartHidden`,
nothing locked or executed. Its `detail` relays the error, which names the login role, the role
it runs as and the backend PID, so a host that posts to a shared surface routes on `code` and
shows its own line rather than relaying `detail`. A host finishes the
stopped run by running its statement again, then runs the new one. Before the swap, a new
statement that itself routes to copy-and-swap can start over instead under `--restart
SCHEMA.TABLE`, which discards the stopped run; a statement that routes anywhere else cannot
take `--restart`, so the stopped run has to be finished, or discarded first with
`pg-sprite discard SCHEMA.TABLE` (`Runner.Discard`,
[below](#discarding-without-running-the-change)). `migrate.RunDesired` and
`migrate.RunDesiredWithRowSecurity` refuse the same way, with the same cause, when the plan for
the table is empty while such a row stands — the table matches the desired schema only because
the stopped run has not changed it yet or has already swapped it in, and the run's row and what
it holds would otherwise stay with nothing to finish them; a non-empty plan meets the row
statement by statement through `Run` and in its index drops. A read of the row that fails stops
`Run` before a verdict, with
nothing executed. A row that is `done` holds nothing. A row this engine cannot judge — in
another format or an unknown phase (a rolling upgrade), in a checkpoint store an older engine
created that no copy-and-swap run has evolved yet, or in a store the connecting role has no
privilege to read — holds the table exactly while the catalog shows that run's shadow or
retained source (the `pgsprite_…_new` or `pgsprite_…_old` relation the engine derives from the
table's name): the same refusal, whose `detail` names the relation and why the row cannot be
judged; `--restart` lifts it only for a statement that routes to copy-and-swap, whose route
then judges the row itself under the table's lock. With neither relation standing, statements route
as they would with no row. `--dry-run` reads the row the same way, imperative and desired-state
alike (`migrate.AdmitStoppedRun`, `migrate.AdmitPlanStoppedRun`, and
`migrate.AdmitRowSecurityStoppedRun` are the checks it makes), and ends in the refusal the
apply would give, at the point the apply gives it. The imperative dry run of the stopped
statement itself is not refused: its plan shows the resume the apply makes, the statement
carrying the `copy-and-swap` route and backend and a `resumes` object naming the phase the run
stopped in, its mode, and when it last saved ([plan report](plan-report.md#statement-fields)),
whatever it routes to against the table's current shape. A desired-state dry run whose plan
starts with the stopped statement is admitted as a resume, and its plan marks that first
statement the same way; the plan's `fingerprint` stays the derived plan's, the one a run pins,
and is equal to the marked plan's by construction. Desired-state execution takes no
`--block-writes`, so it resumes only a run that streamed the table's writes: a run that
blocked them is refused as `resume-mode-mismatch` by the desired-state run and its dry run
alike, and is resumed with `migrate --alter --block-writes` on its own statement.
A host asks the same question with `migrate.ResumesStoppedRun` beside
`migrate.AdmitStoppedRun`: refused by the one, resumed by the other, routed as usual when
neither. Both take a `migrate.StoppedRun`, one read of the table's checkpoint row from
`migrate.ReadStoppedRun`, which the host passes to every forecast of the same statement —
`migrate.CheckCopySwapAcknowledgements`, `migrate.AdmitCopySwapRoute`,
`migrate.AdmitCopySwapPreflight`, and, for a desired-state plan, `migrate.AdmitPlanCopySwapPreflight`
and `migrate.AdmitPlanStoppedRun` —
so a row that finishes or is discarded between two of them cannot give a plan whose admissions
ran as a resume and whose route forecasts a fresh run. The consolidation covers the
checkpoint row, not the table's facts, which `migrate.LiveFacts` reads separately. Every
forecast that returns an error refuses, as `executor.ErrInvariantViolation`, a
`migrate.StoppedRun` read for another table, or the zero one for a statement that names a
table. The zero one passes only where the call never looks at the read, such as
`migrate.AdmitPlanCopySwapPreflight` for a plan with no copy-and-swap statement, so a host
whose tests pass `migrate.StoppedRun{}` meets the refusal at its first routed plan: take the
read with `migrate.ReadStoppedRun` before every such call.

The copy-and-swap preflight's disk measure counts what a resumed run already holds for the
row the same read records. The row is fixed by the read; the shadow and the slot it names are
measured from the catalog when the preflight runs. While they stand, the preflight never asks
the full fresh requirement of a statement the other forecasts plan as a resume; once a finish
or a discard after the read has removed them, nothing is held, and the preflight asks the
fresh requirement, as the table then needs.
A host calling `schemachange.CheckCopySwap` itself passes
`StoppedRun.CheckpointReader(schema, table)` in place of the checkpoint store, for the same
answer from the same read; it refuses a read for another table the same way. The run reads
the row again under the table's lock and decides there either way.

The resume's phase is a
`plan.ResumePhase`; switch on its constants (`plan.ResumeCopying` through `plan.ResumeCutover`)
with a default branch. `plan.ResumeStoppedRun` marks the first statement of its report, the one the host
asked `migrate.ResumesStoppedRun` about. Two paths make no check, deliberately: `ALTER TYPE ... ADD VALUE`
names a type and locks no table, and an enum label is not part of a table's shape, so it
cannot change what a stopped run holds — the label is added and the stopped run still resumes
and finishes; and a reviewed plan's blocking drop of a partitioned table's index (under
`--accept-blocking`) can never meet a stopped run, since copy-and-swap refuses a partitioned
table before it builds anything.

A plan that creates its table checks too. A run's source can be dropped while the run is
stopped (`DROP TABLE ... CASCADE` takes the table and its write fence, not the shadow), and
the run's row, its shadow, and any slot then describe a table that no longer exists. A desired
file that creates a table of that name is refused with the same cause before anything is
created, dry run and apply alike, as the row security doors refuse their own create. The
refusal's detail names the way out: `pg-sprite discard SCHEMA.TABLE`
(`schemachange.Runner.DiscardGone`, [below](#discarding-without-running-the-change)) takes the
run by the table's name and drops its shadow, its slot and publication, and its row; the
shadow may be the last copy of the rows the run copied, so rename it first to keep them. The
file then creates the table. A `cutover` row is the exception: the discard refuses it, since
no table is left to say whether its swap committed, and when it did the retained source
(`_pgsprite_…_old`) is the table's rows before the change and the only copy left, so the
detail says to keep it and to remove the run by hand once the catalog has been read. A host
that routes this cause by its remedy reads `Plan.TableExists`: `false` is this case, where
the stopped run cannot be resumed and only the discard clears it.

**What `--restart` excludes.** It is a copy-and-swap acknowledgement, so it is an error —
before any verdict, with nothing executed or discarded — on a statement the router sends
anywhere else, with `--dry-run`, with `--desired`, or alongside the other two
acknowledgements (`--force`, `--accept-blocking`): each names a different decision about a
different path, and a command carrying two of them is a contradiction, not a combination. An
acknowledgement that names another table than the statement's resolved target is the same
error. `--allow-destructive` is not one of them: it acknowledges the statement's data loss,
and a restart runs the same statement again, so a destructive copy-and-swap restarts with
both.

Through the library, the verbs are `migrate.Run` with `CopySwapOptions.Restart` set to the
acknowledgement, and `schemachange.RunOptions.Restart` on the `Runner` directly; the
`Runner` refuses the committed-swap case as `CauseRestartSwapCommitted`. `migrate.RunDesired`
rejects the field with `ErrRestartNotSupported` before planning anything: a desired plan
resumes a stopped copy-and-swap on its own, and a run that must start over is the stopped
statement run through `Run` — `migrate --alter … --restart SCHEMA.TABLE` on the CLI — before
the plan is run again.

<a id="discarding-without-running-the-change"></a>**Discarding without running the change.** An orchestrator's `Cancel` — end the change and
leave nothing behind, without running it — is
`schemachange.Runner.DiscardByName(ctx, pool, schema, table)`. It takes the table's names and
proves them itself: an ordinary table under the name is proven as below and discarded with
`Runner.Discard`; no ordinary table under it is proven gone and discarded with
`Runner.DiscardGone`. Both proofs ask for replication access first and are taken again without
it on a `*preflight.PrivilegeError`, as the paragraphs below describe. The proof is read before
the table lock, so the table can be dropped, or a table made under its name, in between; the
discard reads the name again under the lock, drops nothing, and `DiscardByName` proves the name
once more and discards under the proof it now takes. A second change of the same kind in the
same call is returned as it stands. The retry covers only the window after the proof: a
table dropped between the name's lookup and its proof fails the proof with
`preflight.ErrTableNotFound`, and a table made there is refused by the gone proof with
`preflight.ErrRelationExists`, both before anything is dropped, so call it again. A refusal of
the proof itself is returned with the zero `Discarded`; every other outcome is `Discard`'s or `DiscardGone`'s, in the table below. On the
CLI it is `pg-sprite discard SCHEMA.TABLE` ([cli.md](cli.md#abandon-a-stopped-copy-and-swap-run)),
which calls `DiscardByName`, prints the [discard report](cli.md#discard-report), and exits 2 for
a refusal before anything was dropped, 1 for a discard that stopped partway, and 0 otherwise.

A host that holds its own proof calls the two discards directly.
`schemachange.Runner.Discard(ctx, pool, shape)` takes a `preflight.CopySwapShape`
(`preflight.CheckPrivileges` with `TierCopyAndSwap`, and `LogicalDecoding` set when the stopped
run may be a live one, then `preflight.CheckCopySwapShape`), not a target: a discard grows
nothing, so it is not asked for the disk or the slot headroom the stopped run itself holds.
Under the table lock it reads the name again, and refuses as `cutover-relation-replaced` before
anything is dropped when no relation bears it (wrapping `preflight.ErrTableNotFound`) or when
the relation under it is not the one the shape was proven on.

A host that does not know whether the stopped run is live or offline proves the shape the way
the command does: `CheckPrivileges` with `LogicalDecoding` first, and when that returns a
`*preflight.PrivilegeError`, again without it, then `CheckCopySwapShape` with the role either
call proved. A role without replication access can then still discard an offline run, which
holds no slot; a live run's slot is refused under that proof, before anything is dropped, with
`preflight.ErrCopySwapProofMismatch`, and the first call's `PrivilegeError` names the grant
that gives the access.

The shape check reads the table as it stands now, so a table that has changed shape since the
run stopped — a user trigger, a foreign key, or a dependent view added — has no
`CopySwapShape` to hand to `Discard`, and `pg-sprite discard` refuses it with the
preflight's cause and exit 2. The operator then removes the run by hand, with no run
in flight: delete the table's row from `pgsprite.pgsprite_checkpoint`, drop the shadow
(`_pgsprite_…_new` in the table's schema), and for a blocked-writes run drop the
`pgsprite_write_fence` trigger from the table; `pg-sprite reap` (`Store.ReapOrphanSlots`) then
drops a live run's slot and publication, which no row names any more. A `cutover` row is not
removed this way: read the catalog first, since a swap that committed is finished by running
the statement again.

A table dropped after its run stopped has no shape to prove, so it has its own proof and its
own call: `preflight.CheckTableGone(ctx, pool, schema, table, logicalDecoding)` proves that no
relation bears the name (and, with `logicalDecoding`, the role's replication access, retried
without it on a `*preflight.PrivilegeError` as above), and
`schemachange.Runner.DiscardGone(ctx, pool, gone)` discards under it. `DROP TABLE ... CASCADE`
takes a blocked-writes run's fence with the table and leaves the shadow, a live run's slot and
publication, and the row; everything is found by the table's names, which the lock, the
shadow's name, the slot's name, and the row are keyed on. The call drops the shadow only when
it is the relation, by OID and owner, the row's proof records; then the slot the row names;
then the row. The slot and its publication, which `DROP TABLE` leaves publishing no table, go
through `decode.DropSlotOfGoneTable` (or `decode.DropIdleSlotOfGoneTable` for a slot no row
names), which with `decode.DropSlotOfDroppedSource` are the drops that take such a
publication as the engine's, each under a proof that the run's table is gone;
`decode.DropSlot`, `decode.DropIdleSlot`, and `Store.ReapOrphanSlots` refuse it, so a host
removing such a run by hand calls `DiscardGone` rather than `DropSlot`. A table dropped and
made again under its name is not gone, so `preflight.CheckTableGone` refuses it with
`preflight.ErrRelationExists` and `DiscardGone` does not take the run; `Discard`, on the new
table's shape proof, takes it instead: when no relation bears the source OID the row's shadow proof
records, it mints a `preflight.DroppedSource` under the table's lock and drops the slot with
the publication the source's drop emptied through `decode.DropSlotOfDroppedSource`, and sets
`Discarded.SourceReplaced`. A host that calls `decode.DropSlot` or
`decode.DropIdleSlot` itself can call `decode.CheckPublicationDroppable` first: it refuses
the publication those drops would leave standing once the slot is gone, so the host can refuse
before dropping anything. It judges as those two drops do, not as the drops that take a
publication of no table.
`WriteFence` is always false: the fence went with the table, so there is none to drop, and
false does not mean one is left. The shadow is dropped as the role the row records as its
owner, so the connected role must be a member of it, and the publication drop needs its
ownership. The outcomes are `Discard`'s, plus the refusals the table's absence brings, in
the table below; a host's `Cancel` that finds the table gone (`preflight.ErrTableNotFound`
from `CheckPrivileges`) calls it instead of removing the run by hand, and `DiscardByName`,
with `pg-sprite discard SCHEMA.TABLE` through it, makes that choice itself.

A live row's slot is dropped with `decode.DropSlot`, which waits for a walsender holding it,
bounded only by the context `Discard` is given, so a host's `Cancel` passes a deadline. The
shadow drop and the write fence removal each take `ACCESS EXCLUSIVE` under the `Runner`'s
`RunOptions.Shadow.LockTimeout` (3s when zero), and so does `DiscardGone`'s shadow drop; a
host passes the same lock budget it gives a run (`CopySwapOptions.LockTimeout`), as
`pg-sprite discard --lock-timeout` does. The budget must be at least 1ms and shorter than
the drops' statement timeout (`RunOptions.Shadow.StatementTimeout`, 30s when zero).
`NewRunner` refuses a budget outside those bounds with `schemachange.ErrInvalidOptions`,
before any discard runs, as the CLI refuses the flag, since a drop held that long would end on
the statement timeout (SQLSTATE `57014`) rather than the lock timeout. `Discard`'s write fence
removal locks the source, so it first waits outside the lock queue, through
`executor.AwaitAccessExclusive` as each cutover attempt does, for at most that lock timeout,
while a reader or writer holds the source; a holder that outlasts the wait stops the discard
before the lock is requested with the `*executor.LingeringHolderError` naming it, which
`executor.OutcomeCode` maps to `budget-lock-exceeded`, the shadow already dropped and the
fence and the row standing. `RunOptions.Cutover.Clock` and `Sleep` time that wait. The shadow
drop locks only the shadow, which no application reads, so it requests its lock at once, and
one that waits its budget out returns the server's lock-timeout error (SQLSTATE `55P03`).
Either way a second `Discard` finishes the job once the holder is gone. Every error comes
back beside a `Discarded` that names what the call dropped before it.

| Outcome | What it means | What the adapter does |
| --- | --- | --- |
| `Discarded` with `Nothing()` false | The call held the table lock, and dropped what the stopped run left in the restart's order — the shadow (`Shadow`), the hold on the source (`Slot` and `Publication` for a live row, `WriteFence` for a blocked-writes row), then the row (`RowPhase` is the phase it was in, any phase but `done`, a `failed` row included). With no row, a shadow or fence under the table's names and a slot and publication of its derived name are dropped the same way, the slot as the orphan reaper drops one. `SourceReplaced` is true when no relation bears the source OID a live row's shadow proof records: the table under the name was made after the run stopped, the publication the source's drop emptied went with the slot, and the shadow dropped may have held the only copy of the old table's rows | Done: the table is as if no run had started, and the next `Run` of any statement starts from the beginning |
| `Discarded` with `Nothing()` true, nil error | Nothing of a run stands on the table | Done. This is the answer to a discard called again after one that completed, so a `Cancel` retried after a crash is safe to repeat |
| `*dbconn.TableLockHeldError` | A run, or another discard, holds the table lock; the call waited for nothing and touched nothing; `executor.OutcomeCode` maps it to `table-lock-held`, and the CLI reports that cause | Stop the run first (cancel its context and wait for `Run` to return), then call `Discard` again |
| error wrapping `dbconn.ErrSessionStartHidden` | The `dbconn.Config` logs in as one role and runs as another that cannot read when its own session started, so the table lock was never taken and nothing was dropped; `executor.OutcomeCode` maps it to `table-lock-unconfirmed`, and the CLI reports that cause | Connect as the role directly, or grant it `pg_read_all_stats`, which also lets it read every session's query text and statistics across the cluster, then call `Discard` again |
| `restart-swap-committed` | The row is in `cutover` and the catalog shows its swap committed: the new table is live under the source's name. Nothing was dropped | The change cannot be discarded. Run the same statement again, without a restart, to finish it; undoing it is a new schema change |
| `resume-row-terminal` | The row is `done`: the change completed. Nothing was dropped | Treat the change as applied; a `KeepOld` rollback window is the caller's own to end |
| `resume-row-mismatch` | The row names a slot other than the table's derived name. Nothing was dropped | Operator: the row is not this table's run's; inspect it before deleting anything |
| `resume-slot-foreign` | No row records the table's run, and a slot of its derived name is named by a live row of another table: two tables can derive the same name, and the slot is that table's run's. When that row already stands, the call refuses before dropping anything and `Discarded` names nothing; only a row saved between that reading and the slot's drop is met after the shadow and fence are gone, and `Discarded` then names them | Leave the slot; it is the other run's. Once that run ends, `Discard` again drops the slot if it is still there |
| `resume-publication-foreign` | The publication of the slot's name, a live row's or one no row records, is in a shape the slot's drop would refuse, such as one emptied by hand while the run's source stands. A live row's publication that the run's own source's drop emptied, under a table made again under the name, is dropped with the slot instead. Nothing was dropped; `RunOptions.Restart` refuses the same row the same way. A publication altered after the check is still met at the drop, after the shadow and the slot are gone, as an error wrapping `decode.ErrSlotDroppedPublicationLeft` | Operator: read the publication, drop it (`DROP PUBLICATION`) or alter it back to the run's table, and `Discard` again |
| error wrapping `decode.ErrSlotActive` | No row records the table's derived slot and a process holds it, so the discard, which drops such a slot only as the reaper would, left it. When the catalog already shows the slot held, the call refuses before dropping anything and `Discarded` names nothing; only a holder that attaches between that reading and the drop is met after the shadow and fence are gone, and `Discarded` then names them. Match it with `errors.Is(err, decode.ErrSlotActive)`: it carries no refusal cause | Find the holder, end it, and call `Discard` again |
| error wrapping `schemachange.ErrLockReleaseFailed` | The discard completed: everything `Discarded` names is dropped and nothing it found is left; only the release of the table lock afterwards failed. The server frees the lock when it ends the lock's session. A release that found the lock no longer held is not this error but a `dbconn.ErrInvariantViolation`, since the drops may have run without the lock's exclusion | Treat the discard as done; a `Run` or `Discard` that meets the lock before the server frees it is refused with `*dbconn.TableLockHeldError` and is retried |
| error wrapping `preflight.ErrCopySwapProofMismatch` | A slot stands to be dropped and the shape, or the `GoneTable`, was proven without replication access. Nothing was dropped | Prove it with replication access and call again |
| `cutover-outcome-ambiguous` (`DiscardGone`) | The row is in `cutover` and no relation bears the table's name, so the catalog cannot say whether the swap committed. Nothing was dropped | Operator: read the catalog; neither the shadow nor a retained `_old` table can be proven the run's to drop. When the swap committed, the `_old` table is the only copy of the rows left, so keep it |
| `shadow-foreign-relation` (`DiscardGone`) | A relation under the shadow's name is not the shadow the row's proof records, by OID, kind, or owner. Nothing was dropped | Operator: the relation is not the run's; remove or rename it, then call again |
| `shadow-unrecorded` (`DiscardGone`) | No row, and a relation bears the shadow's name: with the table gone, nothing says whose it is. Nothing was dropped | Operator: drop it by hand once it is known not to be wanted, then call again for any slot left |
| `resume-source-changed` (`DiscardGone`) | The row's source, by the OID its proof records, still exists under another name: it was renamed or moved to another schema, not dropped, and a blocked-writes run's fence is still on it. Nothing was dropped | Operator: rename the table back, then discard it with `Discard` under its shape proof |
| error wrapping `preflight.ErrRelationExists` (`DiscardGone`, or `CheckTableGone` before it) | A relation bears the name: a table made after the proof was minted, by the time the lock was taken, or a relation of another kind, such as a view. Nothing was dropped | Call `DiscardByName`, which proves the name again and discards a table made under it with `Discard`; from `DiscardByName` this is a relation that is not a table, or a table made under the name a second time within the call, and anything else under the name is the operator's to rename or drop |
| `cutover-relation-replaced` (`Discard`) | Under the table lock the name is borne by no relation (the error also wraps `preflight.ErrTableNotFound`: the table was dropped after the shape was proven) or by a relation other than the one the shape was proven on. Nothing was dropped | Call `DiscardByName`, which proves the name again and discards a dropped table with `DiscardGone`; from `DiscardByName` this is a table dropped or replaced a second time within the call, so call it again |
| error wrapping `*executor.LingeringHolderError` | A reader or writer held the source a fence is on for the whole wait outside the lock queue, `RunOptions.Shadow.LockTimeout`, so the fence removal never requested its lock and no query queued behind it. It names the holder's backend, table, and, when the role can see the session, its state and client; `executor.OutcomeCode` maps it to `budget-lock-exceeded`, and it carries no refusal cause. `Discarded` names the shadow dropped before the wait, and the fence and the row still stand | Call `Discard` again once the holder has ended; nothing the call left is lost, and each step is idempotent |
| error wrapping `*executor.LockWaitError` | The fence removal's wait outside the lock queue ended on its own error, the context ending or a read of `pg_locks` failing, before it requested the lock. `Discarded` names the shadow dropped before the wait, and the fence and the row still stand; the error unwraps to the cause. Its code, `cancelled-by-caller` or `lock-wait-failed`, describes the fence step only: read what stands from `Discarded`, not from the code | Call `Discard` again; each step is idempotent |
| error wrapping an `*executor.BudgetError` on the lock, beside a `*pgconn.PgError` with `Code` `55P03` | A session held the shadow for the whole of `RunOptions.Shadow.LockTimeout`, so the shadow drop gave up without taking its lock, or the fence removal's request, made once the wait saw no reader or writer, timed out behind a holder the wait does not wait for (another schema change or maintenance) or one that arrived after it. `executor.OutcomeCode` maps it to `budget-lock-exceeded`, as it does the lingering holder above, and the `BudgetError`'s `Unwrap` returns the `*pgconn.PgError`; it carries no refusal cause. Any lock wait inside the discard that runs out is typed this way, including one in a checkpoint table read or delete, which runs under the pool's session `lock_timeout`, and `Budget` is always `RunOptions.Shadow.LockTimeout`, so a host whose pool sets a different lock timeout reads the server's error for the bound that ran out. `Discarded` names what the call dropped before it (nothing when the shadow drop was the one held), and the row still records whatever stands | Call `Discard` again once the holder has ended; nothing the call left is lost, and each step is idempotent |
| any other error | A drop failed partway, or the context's deadline ended the wait for a walsender holding a live row's slot. `Discarded` names each leftover the call dropped before it; a drop the error interrupted is not named, though part of it may be gone (a slot dropped before its publication). The row still records whatever stands | Call `Discard` again, after ending a holder if one kept the slot; each step is idempotent, and its `Discarded` names only what that call dropped |

## The engine's own tables in a host's table listing

A copy-and-swap run leaves tables of its own in the target's schema: a stopped run's shadow
(`_pgsprite_<hash>_new`), and, under `KeepOld` (`--keep-old`), the pre-swap table retained
for a rollback window (`_pgsprite_<hash>_old`), whose indexes, extended statistics, and
identity sequences are renamed to `_pgsprite_<hash>_old_<hash>`. `<hash>` is sixteen
lowercase hex digits. None of these is a table a schema file declares, and a host that
treats a live table with no file as one to drop would otherwise plan `DROP TABLE` of a
rollback copy or a resumable run's shadow.

`schemadiff.ListManagedTables` leaves them out, so a host that enumerates a schema's
tables through it — for its undeclared-table check and for the baseline it renders — needs
no change of its own. A host that lists relations another way applies
`schemadiff.IsEngineRelationName(name)`: a name-only check, with no database read, true
exactly for the three derived shapes above and false for a name that merely starts with
`_pgsprite_` (such as `_pgsprite_orders`). The shadow's own indexes and constraints carry
names the server chose and do not match; they belong to the shadow table and leave with it.
The retained table is the operator's to drop when the rollback window ends; the shadow is
ended by finishing, restarting, or discarding the run (see
[Stopping, resuming, and starting over](#stopping-resuming-and-starting-over)).

The engine's checkpoint table lives in its own schema, `pgsprite`, and the planner's scratch
objects in a `pgsprite_scratch_<random>` schema inside a transaction that is always rolled
back; a listing scoped to the host's own schemas never sees either, so neither needs a filter
unless a host manages the `pgsprite` schema itself.

## The engine's own CHECK constraints an online attach adds

The online `ATTACH PARTITION` (see
[Outcomes of an online `ATTACH PARTITION`](#outcomes-of-an-online-attach-partition)) adds
`CHECK` constraints of its own that no schema file declares. Each one's name is
`pgsprite_attach_<kind>_<digest>`, where `<digest>` is the first sixteen lowercase hex digits
of the SHA-256 of the constraint's expression, so a rerun of the same statement finds the
`CHECK` an earlier run added, and a `CHECK` derived from another bound or another set of
columns carries another name and is never taken for the rerun's:

| Kind | On | What it refuses from the moment it is added | When the flow drops it |
| --- | --- | --- | --- |
| `bound` | the table being attached | rows whose key lies outside the new bound, which the `ATTACH` would refuse too | in the `ATTACH`'s own transaction; a stopped run leaves it for the rerun |
| `notnull` | the table being attached | `NULL` in any column the parent declares `NOT NULL` | once, after the last covered column's `SET NOT NULL`; a stopped run leaves it for the rerun, which uses it or drops it |
| `default` | the parent's `DEFAULT` partition | rows whose key lies inside the new bound, which the parent routes there until the `ATTACH` commits | in the `ATTACH`'s own transaction, and by the run itself when it stops without attaching |

A `CHECK` of the parent the flow gives the table keeps the parent's name, because the `ATTACH`
matches it by name; it is the parent's constraint, not the engine's, and it stays.

Each `CHECK` is added `NOT VALID` and validated afterwards. PostgreSQL enforces a `NOT VALID`
`CHECK` for every row inserted or updated from the moment it is added; only the rows already
there wait for the validation. So a `default` `CHECK` left in place, whether `NOT VALID` or
validated, makes every write the parent routes to the `DEFAULT` partition inside the new bound
fail with SQLSTATE `23514` (`check_violation`). That is why the flow refuses a parent with a
`DEFAULT` partition unless the caller accepts that write window, adds the `default` `CHECK` last,
and drops it again whenever a run stops without attaching. The `bound` and `notnull` `CHECK`s
refuse nothing the attach would not refuse anyway, so they are kept for the rerun.

The flow adds them in this order, each step's `CHECK` validated before the next step begins:

1. the `bound` `CHECK` on the table being attached;
2. the parent's `CHECK`s on that table, then one `notnull` `CHECK` covering every column the
   parent declares `NOT NULL`, each column's `SET NOT NULL`, and the drop of the `notnull`
   `CHECK`;
3. the parent's indexes and key constraints, then its foreign keys, which add no `CHECK`;
4. last, the `default` `CHECK` on the `DEFAULT` partition, when the parent has one;
5. the `ATTACH`, which drops the `bound` and `default` `CHECK`s in its own transaction.

So a run that stops at any step leaves at most a `bound` and a `notnull` `CHECK` on the table
being attached. It leaves a `default` `CHECK` on the `DEFAULT` partition only when its process
ends before the drop runs, or when the drop itself fails, in which case the error names the
`CHECK` and the `ALTER TABLE ... DROP CONSTRAINT` that removes it. Rerunning the same statement
drops it, by attaching or by stopping again, unless the rerun is refused as
`attach-partition-bound-unprovable` or `attach-partition-under-another-bound`, which leave the
`CHECK` for an operator. A `CHECK` an earlier run derived from another bound carries another
digest, so a run of a different statement neither uses nor drops it.

Nothing in pg-sprite filters these `CHECK`s out of a constraint read, its own schema diff
included, so a host that reads or diffs the table's constraints while an attach is stopped sees
them. Match the `pgsprite_attach_` prefix and treat them as the attach's state, not drift: rerun
the statement, or abandon the attach. To abandon it, list and drop them with
`AttachLeftovers` and `DropAttachLeftovers` ([Abandoning a stopped attach](#abandoning-a-stopped-attach)),
which hold the parent's table lock so a run cannot race the drop; until then the `bound` `CHECK` keeps refusing rows outside a bound the table will
never have.

## Design constraints the integration imposes

These shape the engine's state and API surface from day one, long before the adapter exists —
they are registered as the `OC-*` invariants in
[invariants § orchestration / control-plane](invariants.md#orchestration--control-plane-oc):

- **Keep PostgreSQL-only machinery inside the adapter.** When the adapter exists, the
  copy-and-swap backend's logical-decoding slot create/cleanup, `REPLICA IDENTITY`, and
  logical-replication preflight, and any later trigger-capture implementation, will all live
  behind `Apply`/`Stop`/`Cancel` so the
  engine-neutral orchestration layer stays untouched
  (OC-6).
- **Shared types stay engine-agnostic** — engine-specific data rides in generic
  `Metadata map[string]string` fields (OC-6).
- **ID namespaces never conflate** — the engine's schema-change identifier is an opaque
  `external_id` to the orchestrator; the orchestrator's user-facing identifier is never routed
  to the engine (OC-5).
- **The orchestrator is an untrusted request source** like the CLI: control requests are
  re-validated against current engine state, fail-closed (OC-1..OC-4; see
  [tcb-model.md](tcb-model.md)).
