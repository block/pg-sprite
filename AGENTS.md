# AGENTS.md

Guidance for AI coding agents working on pg-sprite — an online schema-change engine for
PostgreSQL. Deliberately short: don't restate what you can infer from the code.

This file is canonical. `CLAUDE.md`, `GEMINI.md`, `.cursorrules`, `.goosehints`, and
`.github/copilot-instructions.md` are symlinks to it — edit only this file. Review-agent
checks live in [.agents/checks/review.md](.agents/checks/review.md).

## Two lenses on every change

Judge every PR, design, and review through both lenses — a change that serves one at the
expense of the other needs an explicit decision, not a silent trade:

1. **OSS-first.** pg-sprite aims to be the preferred PostgreSQL online-DDL tool in its own
   right: the CLI works standalone with no orchestrator setup, docs and error messages are
   written for external users, and nothing assumes a Block-internal environment.
2. **Clean SchemaBot integration.** pg-sprite must slot into SchemaBot as an engine behind a
   stable seam: keep the library API, verdict/plan JSON contracts, and error taxonomy
   adapter-friendly, and never let the core depend on SchemaBot (or any orchestrator).

## Read SAFETY.md first

This codebase is partitioned into a **safety-critical core** and a periphery.
[SAFETY.md](SAFETY.md) lists which packages are which and the stricter rules that apply inside
the core (proof types, bounded everything, `// INV:` locality, the core dependency list, the
never-import-`block/spirit` rule). Before touching a `pkg/` package, check its row in
SAFETY.md — the review bar and the AI-assistance posture differ by side.

## Build and test

```sh
make setup       # one-time: configure git hooks (core.hooksPath .githooks)
make build       # build ./... and bin/pg-sprite
make test        # full suite; integration tests need Docker
make test-unit   # SKIP_INTEGRATION=1, no Docker
make test-db     # suite against the compose DB (make db-up first); PG_DSN
make test-supported-postgres  # full suite on every major 14 -> 18
make test-aws-boundary   # AWS-boundary tier (Ministack RDS/Aurora); needs Docker
make lint        # golangci-lint
```

- **Coverage invariant:** no behavior lands without a test that would fail without it; bug
  fixes land with a regression test; the full suite (unit, integration, TLS, version matrix)
  is a merge gate. Full statement: [docs/testing.md](docs/testing.md#the-coverage-invariant);
  test-methodology rules (lifecycle fixtures, two-oracle SQL tests, real fault injection,
  convergence oracle) are the `TM-*` registry in the same doc.
- Always run the full `make test` when the scope of a change is unclear.
- Never assume a test failure is unrelated to your change; investigate it.
- Never increase timeouts to fix flakes; find the root cause — then prove the fix holds with
  `scripts/test-flaky.sh <TestName> [iterations] [package]` before declaring it fixed.
- Integration tests run against real PostgreSQL (testcontainers); `PG_VERSION` selects the
  major (default 16), CI runs the matrix 14 → 18. Core logic is validated against a real
  database — no mocked-DB tests for core logic.

## Supabase image maintenance

When changing or reviewing the Supabase fixture, tests, or compatibility guide,
check upstream releases for the images pinned in `compose/supabase.yml`. Flag
available stable updates, explicitly calling out major-version drift, with the
current and candidate versions, release-note
links, and relevant changes to roles, initialization, pooling, or replication.
If release information is unavailable, say the check is incomplete; do not infer
that the pins are current. Propose a separate update PR with the compatibility
risks and validation needed, rather than silently upgrading during unrelated work.
Follow the repo's PR-creation rules below. For an upgrade, preserve version
and digest pins, review the pooler source/version attribution, run the required
Supabase CI job, and update the guide's tested versions and limits together.
See [fixture maintenance](integration/supabase/README.md#maintaining-the-fixture).

## Demo tour

[demo/](demo/) is a runnable product tour and CI's artifact smoke test (`make demo`
interactively, `make demo-check` in CI's `demo` job). Go tests cover the code, not the
artifact — the smoke test is the one check that runs the built `bin/pg-sprite` the way a
user invokes it. It is a contract with the planner and CLI, not documentation: when a change
adds, renames, or removes a planner route, reason, verdict outcome/reason, safer idiom, or a
`migrate`/`diff` JSON field or exit code the demo
asserts on, update `demo/tour.sh` (and its fixtures) in the same PR. Check mode asserts only
on `--json` fields and exit codes — never on human-facing prose. Keep fixtures deterministic
and rerunnable (`demo/seed.sql` resets everything). Run `make demo-check` before declaring
such a change done. The existing Go integration suite stays the correctness oracle; the demo
is a smoke tour of the built binary, not a second test suite.

## Conventions

- **One file per concern, and keep files small.** A file holds one feature or mechanism (its
  types, errors, helpers) with a sibling `_test.go` of the same stem; `pkg/executor/cic_*.go`
  is the shape. Split when a file passes a few hundred lines or its declarations serve more
  than one feature. Small scoped files are cheaper for humans and agents to load and reason
  about, and concurrent work on different features stops colliding in one file. Move code
  with rename-sized diffs so history follows; there is no hard line count.
- Say **"schema change"**, not "migration", in code, CLI output, error messages, and new docs —
  pg-sprite strings surface through orchestrators that ban "migration". Use "migration" only
  when citing external sources (Spirit's `pkg/migration`, peer tools, PostgreSQL docs).
- Use `pkg/dbconn` for connections — never raw `pgx` pools in production code (tests excepted).
  Every session runs under bounded `lock_timeout` / `statement_timeout`; the one exception is
  a caller-owned concurrent index build, whose `statement_timeout` is off and whose stop path
  is the caller's context, `Tracker.CancelBuild`, or an operator's `pg_cancel_backend`.
- Never build SQL by interpolating raw identifiers: any user-supplied or introspected name in
  generated SQL goes through `pgx.Identifier{...}.Sanitize()` (or `quote_ident()` server-side).
- Never string-manipulate connection strings/DSNs — parse (`pgx.ParseConfig`), modify fields,
  re-serialize; string ops break on passwords containing `/`, `@`, or `%`.
- All SQL parsing goes through the real PostgreSQL grammar via `wasilibs/go-pgquery` (Wasm
  `libpg_query`; the cgo `pg_query_go` is the API-compatible escape hatch, not the default),
  with `pkg/statement` as the parse boundary. No `strings.Split(";")`, no hand-parsing; a parse failure is an
  error surfaced to the caller. Shadow-table DDL and checkpoint fingerprints are derived by
  execute-and-introspect on the empty shadow and in the transaction-scoped scratch schema,
  never by AST transformation; the executable-SQL AST edit permitted here is retargeting a single statement's
  one relation name (`pkg/statement` `Qualify`), and, for a `CREATE TABLE`, the foreign-key references it
  carries and the parent of a `PARTITION OF` into the same schema (or stripped back to unqualified
  form), which changes no semantics (see
  [docs/copy-and-swap-design.md](docs/copy-and-swap-design.md#d1--no-durable-scratch-database)).
  The scratch build of a foreign key into another listed schema may also change only the schema
  qualifying that reference: `RetargetForeignKeyReferences` points it at the stand-in schema built
  for that schema's table, and `RetargetForeignKeyDefinition` points the read-back constraint
  definition back, splicing the schema at the position the parser gives and keeping every other
  byte as the server printed it.
  A second executable-SQL edit is permitted for a partitioned table's index build: `OnlyIndex` and
  `PartitionIndex` change one `CREATE INDEX`'s name, target relation, and `ONLY` and `CONCURRENTLY`
  flags, and nothing in its key, expressions, or predicate (see
  [docs/partitioned-index-build-design.md](docs/partitioned-index-build-design.md)).
  A third executable-SQL edit is permitted for the scratch build of a desired `CREATE TABLE` that
  declares a table `CHECK` or `FOREIGN KEY` constraint `NOT VALID`, which `CREATE TABLE` ignores:
  `DeferNotValidConstraints` removes those constraints from the parsed statement, reprints the rest
  through the deparser, and adds each one after it as `ALTER TABLE ... ADD CONSTRAINT ... NOT VALID`.
  Every other clause of such a file reaches the scratch table as the deparser prints it, not as
  written; a file with no `NOT VALID` constraint runs as written (see
  [docs/copy-and-swap-design.md](docs/copy-and-swap-design.md#d1--no-durable-scratch-database)).
  A fourth executable-SQL edit is permitted for the online create of a partition: `CreatedPartition`
  builds, from a bare `CREATE TABLE name PARTITION OF parent FOR VALUES ...` or `... DEFAULT`, the
  `ALTER TABLE parent ATTACH PARTITION name` with the same bound that attaches a table of that name,
  reusing the `CREATE`'s own relation and bound nodes unchanged, and reads the deparsed statement
  back to confirm it names the same tables and that its bound's parse tree is the `CREATE`'s,
  node for node. It refuses every other clause of the `CREATE`, and a foreign table's
  `PARTITION OF`, rather than carry it. The `CREATE` itself never runs: in its place the engine
  creates the table as `CREATE TABLE name (LIKE parent INCLUDING ...)` from the parent's catalog
  entry, in the tablespace and with the access method the parent records, then runs that `ATTACH`
  online.
  A fifth executable-SQL edit is permitted for a check constraint replaced under its own name:
  `ReplaceCheckNotValid` takes an `ALTER TABLE` that is exactly `DROP CONSTRAINT c` followed by
  `ADD CONSTRAINT c CHECK (...)` and sets only the added `CHECK`'s `NOT VALID` flags, as
  `AddNotValid` does for a lone add, keeping the drop, the name, and the expression as parsed;
  every other shape is refused.
  A sixth executable-SQL edit is permitted for the safer sequence of a single-command
  `ALTER TABLE ... ADD COLUMN` whose only inline constraints, beside its `DEFAULT`, `NULL`, and
  `NOT NULL`, are plain `CHECK`s: `SplitInlineChecks` removes those checks from the parsed column,
  and reprints, through the deparser, one `ALTER TABLE` on the statement's own relation node that
  carries the `ADD COLUMN` and then each check, its expression node unchanged, as
  `ADD CONSTRAINT ... NOT VALID`, followed by one `VALIDATE CONSTRAINT` each. An unnamed check is
  given the name the server would choose (`defaultConstraintName`, as `AddNotValid` does). It
  refuses an inline `UNIQUE`,
  `PRIMARY KEY`, or `REFERENCES`, a `NO INHERIT` or `DEFERRABLE` check, `IF NOT EXISTS`, and any
  other command beside the `ADD COLUMN`, rather than carry them.
  A separate comparison-only exception permits `RowSecurityChange.CanonicalSQLForNamespace` to erase
  only the validated operation target's schema on a fresh parsed tree. The comparison key
  must already include the canonical namespace and table.
  Validate the expected physical schema and table from the caller’s target configuration;
  never derive those expected values from the SQL being checked. Preserve policy names, roles,
  expressions, qualified helpers, ordering, and duplicates; never execute this projection
  or use it instead of the executor's exact reviewed-SQL comparison. Stored executable SQL
  must remain unchanged.
- Tests use testify (`require` for setup, `assert` for verification), `t.Context()` (in
  cleanups, which run after the context is cancelled, use
  `context.WithoutCancel(t.Context())`), and named polling deadlines — no bare `time.Sleep`
  readiness waits.
- **Test SQL must be readable by humans.** Show the complete DDL statement and desired
  schema in the test that exercises them. Use multiline raw strings for table definitions
  and longer SQL, with one column or clause per line. Do not make readers reconstruct SQL
  from fragments or positional case fields; substituting a safely quoted fixture name is
  fine. Prefer separate named tests for distinct DDL operations over one large matrix.
  Share fixture setup and verification helpers, while keeping the SQL under test visible.
  Treat DDL tests as executable capability documentation: name the operation and expected
  outcome, and briefly explain why it succeeds, is refused, or fails. Explain non-obvious
  expected values and any durable leftovers. A passing refusal test proves safe rejection,
  not support for executing the change. Use copy-and-swap for the engine path; reserve
  table rewrite for PostgreSQL's physical operation.
- Errors: wrap with context and identifiers (`fmt.Errorf("create slot %s: %w", name, err)`);
  never log-and-continue; no silent branch cases; no `nolint`; no `--no-verify`.

## Go maxims

- **"A little copying is better than a little dependency."** Small mechanics (retry/backoff, CA
  loading, keepalives, tiny helpers) are hand-written or copied with an attributing comment —
  never imported. Take pinned dependencies only for load-bearing expertise (the parser, the wire
  protocol); a dependency inside a core package needs a recorded decision (see
  [SAFETY.md](SAFETY.md)). **Never import `github.com/block/spirit` as a module** — port ideas
  with citations, not code.
- **Expose the smallest interface that does the job.** Export domain types and their validating
  constructors, not internals; no re-exports or plain-delegation wrappers — callers import the
  source package.
- **Clear is better than clever.** No clever SQL, no dense compound predicates — extract a named
  helper for any 3+-term or state-machine conditional. Separate error handling from state
  decisions. This code gets read during incidents; readability outranks ease of use and
  performance here (correctness outranks both).
- **Minimize state; derive rather than store.** If a value can be recomputed from the database
  or the checkpoint, don't persist it.
- **Don't conflate causes.** No `if err != nil || value == nil` when the cases mean different
  things; no deduping unrelated branches with `||` — separate branches calling a shared helper.
- Concurrency: `wg.Go(...)`; `context.WithoutCancel(ctx)` for background goroutines that must
  outlive a request; snapshot shared state under one lock acquisition, not several.
- Cleanup: close errors are logged, not discarded — no bare `_ = x.Close()` (one exception: a
  redundant safety closer on a handle someone else owns discards its guaranteed
  already-closed error).
- State comparisons use typed constants and helpers, never raw string matching.
- **Never panic in library code.** Invariant violations return `ErrInvariantViolation`
  fail-closed (see [SAFETY.md](SAFETY.md)); panics are reserved for provable programmer error
  at startup.
- **Match Postgres errors by SQLSTATE** (`errors.As` → `*pgconn.PgError`, branch on `.Code`),
  never by message text — error text varies by server version and locale. Sentinel/typed
  errors are compared with `errors.Is`/`As` at boundaries.
- **Every goroutine has an owner, a bounded lifetime, and a stop path** — no fire-and-forget
  `go func()`.
- **Core logic takes time from an injected clock**, not inline `time.Now()`/`time.Sleep` —
  deterministic tests depend on it.
- Comments describe *what* and *why*, never history — no bug/PR references, no
  "previously X" notes, no counts or thresholds that go stale; move comments with the code
  they explain.
- Tests assert specific values, not just existence; no negative regression tests for removed
  behavior. Log messages state what *will* happen, not what *might* ("will block", not
  "may be blocked").
- Never reference internal company details (cluster names, hostnames, org names) in code,
  comments, commits, or PRs — this is a public repo.

## Capability statement

[docs/capabilities.md](docs/capabilities.md) is the canonical support matrix (every
operation and object type, tiered supported / planned / out of scope, with reasons);
[docs/limitations.md](docs/limitations.md) explains current refusal mechanics, and the
README's "What pg-sprite does not do yet" section is the short-form pointer: each of its
bullets summarizes an entry in limitations.md's "Boundaries at a glance", so a change to that
entry rewrites its README bullet in the same PR. Any PR that
adds, removes, or re-scopes a capability — a planner route, a refusal, a verdict outcome,
a declarative-model boundary — updates all three in the same PR, and every release sweeps
them against the shipped behavior before tagging. A supported row's `maturity` (`ga` or
`preview`) is the answer to "is this generally available?": run
`pg-sprite capabilities --json` rather than inferring it from the ✅ mark. A row that runs
only from a later server major names it in `min_server_major`. A PR that takes a route out
of preview flips its rows to `ga` in the same change, together with `validateMaturity`'s
rule for that route, its `TestValidateRules` case, `TestPreviewRowsAreTheCopySwapRows`,
and the route's sentence in `docs/capabilities-contract.md`. When it is the last route in
preview, the same change moves the README's maturity badge to `ga`, replaces the
`> [!IMPORTANT]` preview notice under the badges, and rewrites any other README sentence
that calls a route preview.

## Logging and observability

- **stdout is the product's output; diagnostics go to stderr.** Command results (verdicts,
  status) are written to the injected writer only; everything diagnostic goes through
  `log/slog`. `--debug` on DB commands enables statement-level tracing (pgx tracelog via
  `pkg/dbconn`) plus lifecycle events; without it, diagnostics are discarded.
- **Log decisions and state transitions, not progress noise.** Static messages; the
  variability goes into attrs with stable snake_case keys, and the same key means the same
  thing everywhere (`schema`, `table`, `total_bytes`, `elapsed`).
- **Logs answer the triage question.** Error- and warn-path logs carry the identifiers an
  operator needs to act — schema, table, database, the operation being attempted — as
  attrs, not buried in prose.
- **One error, one log.** Errors are wrapped and returned; only the entry point logs or
  prints them. `pkg/` packages never log an error they also return.
- **Never log credentials or connection strings** — a DSN/URL carries a password; log host,
  database, and user as separate attrs when needed. Never log row data.
- **Log output is never a test surface.** Tests assert typed outcomes — `errors.Is`/`As`,
  verdict fields, exit codes, JSON output — never log text or human-facing wording. If a
  behavioral difference is visible only in prose, make it machine-readable first (a typed
  field or reason), then test that. The only exception is a renderer's own unit test.
- **Operational quantities ride on logs until there is a metrics runtime.** Durations,
  sizes, and retry counts are logged as attrs. When the long-running phases need real
  metrics, they arrive as OpenTelemetry instruments behind one engine-owned `pkg/metrics`
  with `Record*` helpers — dotted `pgsprite.` names with explicit units, low-cardinality
  snake_case attributes, counters for rare or dangerous branches operators can act on —
  never direct exporter imports in core (the dependency rule in SAFETY.md applies).

Mechanical style rules (doc comments on exported symbols, no `init()`, no package-level
mutable state, no `context.Context` in structs, static slog messages with snake_case keys,
no printing to process stdout) are enforced by `.golangci.yml`, not prose.

## Git and PRs

- Do not create PRs automatically — pushing a branch is fine; opening the PR is the author's
  decision. When asked, create PRs as drafts (`gh pr create --draft`); the author marks ready.
- PR titles carry a prefix: either a conventional commit, `<type>(<scope>): <sentence>`,
  or the Go style, `<package>: <sentence>`. The type is `feat`, `fix`, `docs`, `refactor`,
  `perf`, `test`, `ci`, `build`, `chore`, or `deps`; the scope or package names the area the
  change is about (`planner`, `executor`, `migrate`, `cli`). A change with no package, such
  as a docs, CI, or test-only change, may use a bare type in the Go style (`docs: …`,
  `ci: …`), which the history already does. The sentence says what the
  change does in words a reviewer understands without the diff, starts lowercase, and has
  no trailing period: `feat(planner): refuse to retype or drop a column that a publication
  includes`, `migrate: walk every front door for its stopped-run check`. A plain sentence
  with no prefix is a malformed title. PRs merge as squash commits, so the title becomes
  the commit subject on `main`, where it can no longer be fixed. Pass `--title` explicitly,
  never `--fill` or a commit subject. After creating the PR and after every retitle, run
  this check: it prints the title so you can read it against the change, and exits
  nonzero when the form is wrong or `gh` fails:

  ```bash
  title=$(gh pr view <n> --json title --jq .title) &&
    printf '%s\n' "$title" &&
    { printf '%s\n' "$title" | grep -Eq '^((feat|fix|docs|refactor|perf|test|ci|build|chore|deps)\([a-z0-9-]+\)!?|[a-z0-9-]+): [a-z0-9-].*[^.]$' ||
      { echo "PR title is not in the required form" >&2; false; }; }
  ```
- Never squash or rewrite history after a human has reviewed (comments or approval) — add
  commits so reviewers can see increments. Squash freely before review.
- Agent disclosure lines (agent name + model) go at the *bottom* of PR bodies and issue
  bodies, after the content.
- Never reply to, post on, or resolve *human* review threads without the author's explicit
  approval — agents do not speak for the author. Automated reviewer (e.g. Copilot) comments
  may be replied to and resolved without separate approval, provided each reply describes the
  fix with a commit link (or a reasoned rejection), is prefixed 🤖, and carries the agent
  disclosure — resolve only after the reply is posted.
- After pushing new commits, refresh the PR title/summary to match — unless a human has
  edited it.
- Upstream large branches with the leaf approach: map the dependency graph, peel off leaf
  changes as small independent PRs first, in topological order.

Design docs live in [docs/](docs/) — start at [docs/README.md](docs/README.md); the invariant
registry is [docs/invariants.md](docs/invariants.md).

> This file grows with the codebase. Keep it short: rules earn a line here only when an agent
> can't infer them from the code.
