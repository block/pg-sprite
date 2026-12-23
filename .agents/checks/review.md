# Review Checks

Checks for AI review agents. The authoritative rules live in [SAFETY.md](../../SAFETY.md),
[AGENTS.md](../../AGENTS.md), and [docs/tcb-model.md](../../docs/tcb-model.md) — this file is
the reviewer's distillation.

- Judge the change through both project lenses: (a) OSS-first — pg-sprite as the preferred
  standalone PostgreSQL online-DDL tool (CLI usable without an orchestrator, external-user
  docs and errors, no Block-internal assumptions); (b) clean SchemaBot integration — a stable
  adapter-friendly seam (library API, verdict/plan JSON, error taxonomy) with the core never
  depending on SchemaBot. Flag changes that serve one lens at the other's expense without a
  recorded decision.
- Look up every touched `pkg/` package in the SAFETY.md partition table first — the review bar
  differs between the safety-critical core and the periphery. Flag core changes with 🌶️ and
  state the blast radius (data corruption, lost writes, wrong-table swap, stranded slot).
- Core packages: every loop, queue, retry, and wait must be bounded. An unbounded anything in
  a core package is a review-blocking defect.
- Dangerous APIs accept proof types (`statement.Statement`, `statement.DesiredSchema`,
  `preflight.PreflightedTable`, `preflight.AbsentTarget`, `preflight.AbsentType`, `preflight.AbsentExtension`,
  `preflight.CreationRole`, `preflight.PrivilegedRole`, `preflight.CopySwapShape`, `preflight.CopySwapTarget`,
  `preflight.GoneTable`, `preflight.DroppedSource`, `schemachange.BuiltShadow`, `checksum.VerifiedShadow`, `checksum.CleanWatermark`,
  `dbconn.TableLock`) with package-private constructors — never a
  raw string or bool that a caller could fabricate. Core code re-verifies its own
  preconditions; it never trusts that the planner or CLI checked.
- `statement.DesiredWithRowSecurity` stays separate from `DesiredSchema`. Its live
  entry points are `executor.PreviewRowSecurity`, `executor.ExecuteRowSecurity`, and
  `executor.ExecuteReviewedRowSecurity`. Preview locks and renders, then rolls back;
  execution verifies convergence before commit, and reviewed execution enforces RS-5
  alongside RS-1..RS-4;
  generic native and create executors must still refuse policy SQL.
- `statement.DesiredEnumType` is a declaration, never an execution input: a desired enum
  type plan reaches the database only as `ALTER TYPE ... ADD VALUE` statements run through
  the imperative pipeline (`preflight.CheckEnumTarget`, ST-7 confirmation), never as SQL
  built and executed beside it.
- `statement.DesiredExtension` is a declaration, never an execution input: a desired extension
  plan reaches the database only as a `CREATE EXTENSION` run through the imperative pipeline
  (`preflight.CheckExtensionAbsent`, ST-7 confirmation), never as SQL built and executed beside it.
- `statement.DesiredSequence` is a declaration, never an execution input: a desired sequence
  plan reaches the database only as a `CREATE SEQUENCE` run through the imperative pipeline
  (`preflight.CheckTableAbsent`, ST-7 confirmation), never as SQL built and executed beside it.
- `statement.DesiredPartitions` is a declaration, never an execution input: a desired
  partitions plan reaches the database only as `CREATE TABLE ... PARTITION OF` statements run
  through the imperative online create of a partition (`executor.CreatePartitionOnline`),
  never as SQL built and executed beside it, and it never drops, detaches, or re-bounds a
  live partition.
- Invariant enforcement points carry a `// INV: <id>` comment matching
  [docs/invariants.md](../../docs/invariants.md); violations use `ErrInvariantViolation`
  naming the ID and abort fail-closed — never a warning, never retried.
- New dependencies inside a core package require a recorded decision (core dependency list:
  `pgx/v5`, `pglogrepl`, stdlib). `github.com/block/spirit` must never be imported as a
  module — ideas are ported with citations, not code.
- Connections go through `pkg/dbconn` (bounded `lock_timeout` / `statement_timeout`) — flag
  raw `pgx` pools in production code. The one sanctioned unbounded server statement is a
  caller-owned concurrent index build; flag any prose that calls that path "bounded" without
  naming its stop path (caller context, `Tracker.CancelBuild`, operator `pg_cancel_backend`).
- SQL parsing goes through `wasilibs/go-pgquery` (Wasm `libpg_query`); flag
  `strings.Split(";")`, any hand-parsing, and imports of the cgo `pg_query_go` (documented
  escape hatch, not the default). A parse failure is an error surfaced to the caller.
  Shadow-table DDL is validated by executing the retargeted statement on the empty shadow and
  checkpoint fingerprints come from the transaction-scoped scratch schema — execute-and-introspect;
  the only executable-SQL AST edit is the single relation retarget reprinted through the deparser.
  `RowSecurityChange.CanonicalSQLForNamespace` may erase only the validated target schema
  on a fresh tree for comparison with a namespace/table key. Preserve every other detail;
  never execute that projection or substitute it for the exact reviewed-SQL comparison.
  Validate the expected physical schema and table from the caller’s target configuration;
  never derive those expected values from the SQL being checked.
  Flag any other AST surgery that constructs the shadow schema, and any fingerprinting of SQL text.
- Generated SQL quotes every user-supplied or introspected identifier
  (`pgx.Identifier{...}.Sanitize()` / `quote_ident()`) — flag raw interpolation of names into
  SQL. Connection strings are parsed and re-serialized (`pgx.ParseConfig`), never
  string-manipulated.
- Terminology: "schema change", not "migration", in code, CLI output, error messages, and new
  docs — flag new occurrences except citations of external sources.
- Errors: wrapped with context and identifiers; no log-and-continue, no silent branch cases,
  no discarded `Close()` errors, no `nolint`, no `--no-verify`. No panics in library code —
  invariant violations return `ErrInvariantViolation` fail-closed. Postgres errors are matched
  by SQLSTATE (`errors.As` → `*pgconn.PgError`, `.Code`), never by message text.
- Goroutines: every goroutine has an owner, a bounded lifetime, and a stop path — flag
  fire-and-forget `go func()`. Core logic takes time from an injected clock — flag inline
  `time.Now()`/`time.Sleep` in core packages.
- Comments describe *what* and *why*, never history — flag bug/PR references,
  "previously X" notes, and counts or thresholds that will go stale. Log messages state what
  *will* happen, not what *might*. No internal company details (cluster names, hostnames,
  org names) in code, comments, commits, or PRs.
- Tests: real PostgreSQL for core logic (no mocked-DB tests), testify, `t.Context()`
  (cleanups use `context.WithoutCancel(t.Context())`), named polling deadlines — flag bare
  `time.Sleep` readiness waits and any timeout increase that masks a flake instead of fixing
  the root cause.
- CI coverage: behavior that varies by PostgreSQL major must be exercised across the
  supported matrix (14–18), not just the default version.
