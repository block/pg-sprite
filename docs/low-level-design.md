# Low-level design: a decoupled schema-migration engine for PostgreSQL

> **This is the detailed / low-level design** — package layout, the `Executor` interface,
> library choices, the copy-and-swap lifecycle internals, the full coverage matrix, table
> requirements, and the decisions remaining for later execution phases. For the conceptual
> overview (the problem, the three-layer architecture, when each pattern is used) start with
> the **[high-level design](high-level-design.md)**. This doc is what you read when
> designing the interfaces and packages.

Working name: **`pg-sprite`**. It is a **separate, purpose-built PostgreSQL tool**, not a port of
[Spirit](https://github.com/block/spirit) and not "Spirit with PostgreSQL support" (Spirit stays
MySQL-only — too many MySQL-isms to retrofit cleanly). The goal is a **decoupled planner → router →
executor** engine in which **copy-and-swap** is only one of several execution strategies. pg-sprite
**derives design practices from several tools**: the copy-and-swap lifecycle and operator model
from Spirit, the shadow-table approach from pg-osc/pg_repack, and the expand/contract executor
from pgroll. See [Spirit's README](https://github.com/block/spirit) for how the original works
(its per-primitive translation to PostgreSQL is in
[mysql-vs-postgresql.md](mysql-vs-postgresql.md#copy-and-swap-executor-spirit-mysql--postgresql-primitive-mapping))
and [high-level-design.md § execution patterns](high-level-design.md#the-execution-patterns-and-when-each-is-chosen)
for where pgroll's expand/contract fits.

## Table of contents

- [Architecture: decoupled planner, router, and executors](#architecture-decoupled-planner-router-and-executors)
  - [Proposed architecture (end-to-end)](#proposed-architecture-end-to-end)
  - [Routing view (which executor handles what)](#routing-view-which-executor-handles-what)
  - [How the planner understands DDL (decided)](#how-the-planner-understands-ddl-decided)
  - [Why this is the right shape](#why-this-is-the-right-shape)
  - [The honest tradeoffs (why this is an *option*, not a free win)](#the-honest-tradeoffs-why-this-is-an-option-not-a-free-win)
  - [v1 stance](#v1-stance)
- [Declarative mode (desired-state schema diff)](#declarative-mode-desired-state-schema-diff)
- [Advisory mode and the force escape hatch](#advisory-mode-and-the-force-escape-hatch)
- [Copy-and-swap executor: lifecycle](#copy-and-swap-executor-lifecycle)
- [Copy and apply ordering (the core correctness subtlety)](#copy-and-apply-ordering-the-core-correctness-subtlety)
- [Coverage and limitations (does this cover every PostgreSQL deployment?)](#coverage-and-limitations-does-this-cover-every-postgresql-deployment)
- [Table requirements and unsupported operations (PostgreSQL analogs)](#table-requirements-and-unsupported-operations-postgresql-analogs)
- [Illustrative component layout (existing and planned)](#illustrative-component-layout-existing-and-planned)
- [Library choices (Go)](#library-choices-go)
- [Design decisions inherited from Spirit (safety over speed)](#design-decisions-inherited-from-spirit-safety-over-speed)
- [Postgres-specific risks to design around](#postgres-specific-risks-to-design-around)
- [Failover during migration: what survives and what doesn't](#failover-during-migration-what-survives-and-what-doesnt)
- [Decisions for later execution phases](#decisions-for-later-execution-phases)
  - [1. CDC mechanism — logical decoding with trigger fallback](#1-cdc-mechanism--logical-decoding-with-trigger-fallback)
  - [2. Scope of v1](#2-scope-of-v1)
  - [3. Repo location / language](#3-repo-location--language)
  - [4. Expand/contract (pgroll) as a second execution backend](#4-expandcontract-pgroll-as-a-second-execution-backend)
  - [5. Declarative diff engine (decided)](#5-declarative-diff-engine-decided)
- [Next step](#next-step)

## Architecture: decoupled planner, router, and executors

This is **not** a single-purpose Spirit port. The system is deliberately split into three
decoupled layers, so that copy-and-swap is only *one* of several interchangeable execution
strategies rather than the whole product:

- **Planner** — parse the change (imperative `--alter` or declarative desired-state diff),
  introspect the live schema, and **classify** every operation as *native-safe*,
  *needs-rewrite*, or *refuse*. *Needs-rewrite* means PostgreSQL would rewrite the
  **table** — a full-table copy under `ACCESS EXCLUSIVE` — so the change belongs to the
  copy-and-swap executor (not that the SQL text needs rewording; safer-sequence
  substitution is a native-safe outcome). The planner decides **what** must change. It has
  no idea *how* any executor works.
- **Router** — given the classified plan plus policy and cluster facts (reversibility
  required? app schema-version aware? logical replication available? table shape?), **choose
  the executor** for each change. The router decides **which strategy**, and is the single
  place migration policy lives.
- **Executors** — interchangeable implementations that decide **how**: `native` DDL,
  **copy-and-swap** (the heavy rewrite executor), and, later, **expand/contract**
  (pgroll-derived, reversible). One `Executor` interface (`Plan`/`Execute`/`Status`/`Abort`)
  is planned; today `pkg/migrate` dispatches on the router's backend. New strategies can be
  added without touching the planner or router.

Spirit informs the *philosophy* (safety over speed, checksum gate, decisions-not-options)
and the *copy-and-swap executor specifically* — not the overall shape. A change-capture seam
inside the copy-and-swap executor, so trigger capture could later stand beside logical
decoding ([change-capture-tradeoff.md](change-capture-tradeoff.md)), is the same idea applied
one level down; today `pkg/applier`'s `Catchup` consumes a `*decode.Stream` directly.

### Proposed architecture (end-to-end)

```
   user: migrate --alter "ALTER TABLE …"   OR   diff --desired schema.sql
                         │
        ╭────────────────▼─────────────────────────────────────────────────────╮
        │  CLI  (Kong)   migrate · pull · diff · fmt · lint · suggest ·        │
        │                capabilities · status                                 │
        ╰────────────────┬─────────────────────────────────────────────────────╯
                         │
   ┌─────────────────────▼──────────────────── PLANNER / front-end (shared) ────┐
   │  pkg/statement   parse ALTER/CREATE (go-pgquery)                           │
   │  pkg/schemadiff  introspect live schema → diff vs desired → ordered ALTERs │
   │  pkg/planner     per op: native-safe | needs-rewrite | refuse              │
   │  pkg/lint        reject unsafe/unsupported up front (offline findings)     │
   │      │                                                                     │
   │      ▼  Plan (ordered steps, classified per operation)                     │
   └──────┬─────────────────────────────────────────────────────────────────────┘
          ▼
   ┌──────────────────── ROUTER  (pick an executor per change) ─────────────────┐
   │  policy + cluster facts: reversibility? app version-aware? logical repl?   │
   │  table shape? → native · copy-and-swap (preview) · expand-contract later   │
   └──────┬─────────────────────────────────────────────────────────────────────┘
          │  planned Executor{ Plan, Execute, Status, Abort }
   ╭──────┴───────────────┬──────────────────────────────┬─────────────────────╮
   ▼                      ▼                               ▼                     ▼
 native                copy-and-swap (Pattern A)       expand/contract        refuse with
 executor              executor (preview)               via pgroll (later)     verdict
 ┌──────────────┐      ┌───────────────────────────-┐   ┌──────────────────┐
 │CONCURRENTLY  │      │1 create shadow table       │   │versioned views,  │
 │NOT VALID +   │      │2 pkg/decode  logical slot  │   │dual schema, app  │
 │  VALIDATE    │      │3 pkg/copier  chunked copy  │   │coordinated,      │
 │USING INDEX   │      │4 pkg/applier ON CONFLICT   │   │reversible        │
 │fast default  │      │5 pkg/checksum gate         │   └──────────────────┘
 │(lock_timeout │      │6 cutover: ACCESS EXCLUSIVE │
 │ + retry)     │      │   swap (lock_timeout+retry)│
 └──────┬───────┘      │  + checkpoint / resume     │
        │              └─────────────┬──────────────┘
        │                            │
   ┌────┴────────────────────────────┴──── cross-cutting ──────────────────────┐
   │  pkg/dbconn   pgx pool · TLS/RDS CA · pg_terminate_backend · retries      │
   │  pkg/copier   chunk-time target · slot-lag ceiling: decode + applier      │
   └────┬──────────────────────────────────────────────────────────────────────┘
        │
   ╭────▼─────────────────────────── PostgreSQL ───────────────────────────────╮
   │  WRITER  (DDL + copy + cutover; logical replication slot lives here)      │
   │  READERS (lag signal for throttling; reached via reader endpoint)         │
   ╰───────────────────────────────────────────────────────────────────────────╯
```

### Routing view (which executor handles what)

```
                ╭──────────────────────────────────────────────╮
                │  Planner (shared): parse · introspect ·      │
                │  declarative diff · classify · lint/refuse   │
                ╰───────────────────────┬──────────────────────╯
                                        │ Plan
                                        ▼
                ╭──────────────────────────────────────────────╮
                │  Router: pick an executor per change         │
                ╰───────────────────────┬──────────────────────╯
                                        │ routes each change to the best executor
        ╭───────────────┬───────────────┼─────────────────────────┬─────────────╮
        ▼               ▼               ▼                         ▼             ▼
   native DDL     log-based         expand/contract            (future          refuse /
   executor       copy-and-swap     via pgroll                  backends)        manual
   CONCURRENTLY   executor          (Pattern B, reversible)
   NOT VALID …    (Pattern A)
```

### How the planner understands DDL (decided)

The DDL-understanding mechanism — the equivalent of Spirit's TiDB parser — is a **layered
hybrid**, decided deliberately rather than inherited, mapping each function to the mechanism
that serves it best:

- **Classification** parses with the real PostgreSQL grammar via
  [`wasilibs/go-pgquery`](https://github.com/wasilibs/go-pgquery) — `libpg_query` compiled to
  WebAssembly, executed in-process by wazero. Same grammar as the server, pure-Go builds (no
  cgo toolchain), and a parser crash is a recoverable Go error rather than a process-wide
  segfault — containment that matters in a shared process owning in-flight migrations. The Wasm
  module is embedded at build time (`go:embed`); nothing is downloaded at runtime. The cgo
  [`pg_query_go`](https://github.com/pganalyze/pg_query_go) is the documented escape hatch —
  API-compatible, a one-file swap.
- **Declarative desired-state input** uses **execute-and-introspect** today: execute the desired
  DDL in a transaction-scoped scratch schema, introspect the canonical model from PostgreSQL's
  catalogs, and always roll back. This supplies semantic validation without AST transformation.
- **Copy-and-swap shadow DDL and checkpoint fingerprints** also use execute-and-introspect. The
  gated DDL executes against the empty shadow, while its after-schema fingerprint reuses the
  transaction-scoped scratch schema. No durable scratch database is involved; the complete
  decision is [D1](copy-and-swap-design.md#d1--no-durable-scratch-database).

Classification still *predicts* lock/rewrite behaviour — an empty scratch table reveals nothing
about a 2 TB rewrite — so execute-and-introspect complements the classifier, never replaces it.
A structured operations DSL (pgroll-style) and catalog-snapshot diffing are noted as possible
future *additional* front doors for declarative mode, not the primary.

### Why this is the right shape

This is exactly the answer to *"why build only copy-and-swap when pgroll already wins some
cases?"* — **we don't have to choose globally.** A shared planner lets us pick the best
pattern *per migration*:

- **native** for the majority (the ➖/❌ rows in [postgres-online-ddl-reference](postgres-online-ddl-reference.md));
- **log-based copy-and-swap** for transparent, heavy physical rewrites (`int→bigint`, repack)
  where the change is invisible to the app — see the pattern comparison in
  [high-level-design.md](high-level-design.md#the-execution-patterns-and-when-each-is-chosen);
- **expand/contract via pgroll** for prod-critical breaking changes where **instant
  reversibility** and **two live schema versions** matter more than transparency.

The classifier, declarative diff, dry-run, lint, and status reporting are shared by every
backend. An `Executor` interface (`Plan`, `Execute`, `Status`, `Abort`) is also
planned; `pkg/executor` currently provides the native backend — the bounded optimistic
attempt, the caller-owned concurrent index build with invalid-index recovery, the autocommit
safer-sequence runner, the greenfield create path, and the accepted-blocking primitive — and
`pkg/schemachange` provides the in-house copy-and-swap backend, in preview: `migrate` runs it
only when `--copy-and-swap` opens the route, and it carries a rewrite-requiring
`ALTER COLUMN TYPE` today. Every other `needs-rewrite` change, and every copy-and-swap route the
run did not open, is refused rather than delegated to an external tool. pgroll remains a
possible later backend.

### The honest tradeoffs (why this is an *option*, not a free win)

Routing to pgroll buys reversibility, but the patterns are not silently interchangeable — the
**operational contract differs by backend**, so the choice surfaces to the user:

- **App-awareness is pattern-intrinsic, not a tool feature.** copy-and-swap is transparent
  (same table name, no app changes); pgroll's reversibility *requires* the app to be
  schema-version aware (`search_path`, two versions live, `start`→rollout→`complete`). You get
  reversibility **or** transparency per migration — not both at once — because they are
  properties of the chosen pattern.
- **Reversibility is bounded to the rollout window.** pgroll's instant rollback applies
  *before* `complete`; once contracted, rolling back is another migration — same as
  copy-and-swap. The benefit is real but time-boxed.
- **Two lifecycles to unify.** copy-and-swap is one-shot; pgroll is a stateful
  start/complete/rollback machine with its own migration history. A shared `status`/resume
  layer must model both, which is real complexity.
- **Dependency coupling.** pgroll is Go (reusable), but wrapping it (library or subprocess)
  brings its version surface, its trigger-based backfill, and its error model along.
- **Tension with "decisions, not options."** A second pattern is a real user-facing choice. To
  stay faithful to the philosophy it needs a **clear default and a narrow, well-signposted
  opt-in** (e.g. auto-route, with `--strategy=expand-contract` only when reversibility is
  explicitly requested), not a bare menu of equal options.

### v1 stance

Build the **planner + router + native executor** first, then the in-house copy-and-swap executor.
A `needs-rewrite` result the copy-and-swap engine does not carry, or one whose run did not open
the preview route, is a first-class refusal with the reason and a safer native alternative where
one exists. It is never delegated to an external copy tool. Design the `Executor` interface so
expand/contract can be added later without reworking the front-end.

## Declarative mode (desired-state schema diff)

The engine supports **two ways to express a change**, mirroring Spirit's imperative
(`migrate --alter`) and declarative (`diff` / `fmt` over canonical schema files) front-ends:

- **Imperative** — the user supplies the `ALTER` directly.
- **Declarative** — the user supplies the **desired end-state** as a `CREATE TABLE` (typically
  a checked-in `.sql` schema file), and the engine **derives the `ALTER`** by diffing it
  against the live table. This is the analog of Spirit's `diff`/declarative schema workflow.

Declarative mode is a **front-end that produces statements**, which then flow into the exact
same pipeline as imperative input (classify → native-safe DDL, or shadow-table copy):

```
desired CREATE TABLE (file)  ─┐
                              ├─▶  diff engine  ─▶  derived ALTER / CREATE INDEX / ...
live schema (introspected)  ─┘                          │
                                                        ▼
                              (same as imperative)  classify ─▶ native DDL  | shadow copy
```

### How the diff is derived

1. **Parse desired state** at the `pkg/statement` boundary for admission and scoping, then
   execute it in a transaction-scoped scratch schema and introspect the catalogs into a
   normalized table model (columns, types, defaults, nullability, identity/sequences,
   constraints, indexes).
2. **Introspect live state** from the catalogs (`pg_attribute`, `pg_constraint`, `pg_index`,
   `pg_attrdef`, …) into the same normalized model.
3. **Canonicalize both** so the comparison ignores cosmetic differences — type aliases
   (`int4` ↔ `integer`, `varchar` ↔ `character varying`), default formatting, column order
   where it doesn't matter, implicit names. (This is what a `fmt` subcommand also does to a
   schema file on its own.)
4. **Diff** the two models and emit the minimal set of statements: `ADD/DROP/ALTER COLUMN`,
   `ADD/DROP CONSTRAINT`, `CREATE/DROP INDEX`, default/nullability changes, etc., in a
   **dependency-correct order** (e.g. add a column before an index that references it).
   Columns are compared **by name**: a live table whose columns are ordered differently from
   the desired file converges to "no changes". Attribute order carries no semantics in
   PostgreSQL and cannot be changed in place, so — unlike some declarative MySQL tooling —
   column order is deliberately out of scope for convergence.
5. **Hand the derived statements to the same classifier**, so a declarative change that turns
   out to be, say, a binary-coercible type widening still takes the native fast path, and only
   a genuine rewrite triggers a copy.

### Safety rules (inherited philosophy: surprise-free, decisions-not-options)

- **Destructive changes need confirmation.** Dropping a column, constraint, or index —
  anything that loses data or a guarantee (a unique index discards the same uniqueness
  guarantee as a unique constraint) — is never inferred silently from "it's missing in the
  desired file": desired-state execution refuses a destructive plan whole unless the run pins
  the reviewed plan's fingerprint and names the table, and the imperative
  front door runs a dropped column, constraint, or `NOT NULL` only when
  `--allow-destructive SCHEMA.TABLE` names the table (RF-10); destructive statements are
  flagged in the plan output either way.
- **Unsupported constructs are refused, never guessed.** The desired file admits one
  unqualified `CREATE TABLE` plus `CREATE INDEX` statements on it; each rule is a typed error.
  For a foreign key, the scratch build first creates an empty
  `LIKE ... INCLUDING INDEXES` copy of each referenced table, so an unqualified reference
  binds to the copy rather than resolving through the search_path to a live table it would
  lock. A reference qualified with a schema the request lists in `ForeignKeySchemas` binds
  the same way, to a copy in a stand-in schema made for that schema, and the stand-in's name
  is mapped back to the listed schema before the plan compares the key with the live one. A
  qualified reference into any other schema is refused before the scratch build: one into
  the target schema asks to be left unqualified, one into a schema on the read path or one
  the request does not list is refused with `declarative-foreign-key`, and one into a system
  schema is refused at admission. An added foreign key runs as `NOT VALID` then
  `VALIDATE CONSTRAINT`, a new table is created with its foreign keys, and a dropped foreign
  key runs as a destructive, checked `DROP CONSTRAINT`, except one the file cannot declare,
  such as a key into a schema the request does not list, whose drop is refused with
  `declarative-foreign-key`. Dropping a foreign key locks the table it references too, so
  the wait outside the lock queue reads that table from the catalog and waits there as
  well. Changes
  the plan cannot express — identity or generation changes on an existing column, adopting a
  sequence-backed (serial) default whose sequence only existed in the rolled-back scratch
  transaction — are refused as unsupported rather than emitted as an unexecutable plan.
- **Renames are ambiguous and are not guessed.** A column present in live but absent in desired
  plus a new column in desired is, by default, a *drop + add*, not a rename. Rename intent must
  eventually be stated explicitly; no rename-intent flag exists today. The engine does not
  heuristically pair columns. The imperative path classifies a direct column or table rename
  `app-breaking-rename` and refuses it as `rewrite-required`: the catalog flip is metadata-only
  for PostgreSQL, but it cannot land atomically across running application instances, and no
  safer sequence can be built from the statement alone. For a column the safe sequence is
  expand/contract (add the new column, dual-write and backfill, switch reads, drop the old
  column separately — guidance `expand-contract-column`); for a table, coordinate the rename
  with the application deploy that adopts the new name (guidance
  `coordinated-table-rename`). `--force SCHEMA.TABLE` runs the submitted rename as a blind
  bounded attempt for the operator who has done that coordination.
- **Diff is review-only.** `diff` prints every derived statement and its classified route without
  executing. A copy-and-swap route renders as executable when the engine carries the operation
  (a rewrite-requiring `ALTER COLUMN TYPE`) and as unavailable otherwise.
- **Out-of-band drift is surfaced, not steamrolled.** If the live table differs from what the
  desired file's base assumed, the diff makes that visible rather than blindly forcing the
  end state.

### Why this matters

Declarative mode lets schemas live as **reviewed, version-controlled `.sql` files** and lets
CI compute "what would change" — while reusing classify → route and, through
`migrate --desired`, the same execution backends. It is purely additive: the imperative `--alter`
path remains the execution primitive.

### Diff engine

`pkg/schemadiff` is an in-house execute-and-introspect implementation. It executes desired DDL
in a transaction-scoped scratch schema, introspects desired and live catalogs, and emits an
ordered declarative diff. It does not wrap `stripe/pg-schema-diff`; planner output remains a
request, not a permission.

## Advisory mode and the force escape hatch

The [advisory behaviour](high-level-design.md#advisory-mode-suggest-the-safe-rewrite-dont-silently-run-the-risky-one)
is a property of the **planner's classifier output**, not a separate code path. Every current
`planner.Decision` carries the operation, route, typed reason, and safer SQL where applicable.
The CLI renders that output in `diff` and `migrate --dry-run`, and the offline `suggest`
command (`pkg/suggest`) emits it as a standalone advisory report — original → recommended
with typed reason and caveat metadata, never executing anything.

### What the classifier emits per operation

For each parsed statement the classifier produces a record along the lines of:

- `original` — the statement as the user wrote it.
- `class` — `native-safe` · `needs-rewrite` (routed to copy-and-swap) · `refuse`.
- `recommended` — the safer native form when the literal is risky as written
  (e.g. `CREATE INDEX` → `CREATE INDEX CONCURRENTLY`; `ADD CONSTRAINT` → `ADD … NOT VALID` +
  `VALIDATE`; `ADD PRIMARY KEY` → unique index `CONCURRENTLY` + `ADD PRIMARY KEY USING INDEX`).
  The recommendation converges on the same declared end state but is **not** a semantic
  equivalent of the original — it carries different locking, transactionality, and failure
  modes (a failed `CONCURRENTLY` build leaves an `INVALID` index the executor must detect via
  `pg_index.indisvalid` and recover), so executing it is the engine's job, not the user's.
- Richer `risk`, `reversible`, and `requires_app_coordination` metadata is a future extension.

Classification belongs to `pkg/planner`; `pkg/statement` supplies typed operations and
`pkg/lint` maps the classifier's decisions to offline findings with typed codes.

### CLI behaviour (modes)

| Invocation | Behaviour |
| --- | --- |
| `lint` | Offline (no database): classify every statement with zero live facts and report typed findings — unsupported operations and a `CONCURRENTLY` operation inside an explicit `BEGIN` … `COMMIT` block, which PostgreSQL refuses, are errors (non-zero exit), blocking idioms (with the safer SQL), conservative rewrites, and destructive drops are warnings. With `--desired`, it runs the desired-file admission instead and prints the refusal verdict (exit 2) for a file `diff` and `migrate --desired` would refuse. |
| `diff` / `migrate --dry-run` | Print the classified, routed plan and safer SQL where applicable. **Never writes the live table.** `diff` has no `--dry-run` flag because it never executes the plan (its desired-state diff does run the desired DDL in an always-rolled-back scratch transaction — see the scratch-schema note above). |
| `migrate` (default) | Run the statement gate, classify and route exactly as dry-run would, then execute the routed SQL: the planner's **safer native sequence by default** when the submitted form blocks, the submitted form as a bounded optimistic attempt otherwise. The verdict's `executed_sql` reports the substitution. |
| `migrate --force` | Run the statement **exactly as submitted**, overriding a safer-sequence substitution or a rewrite-required / backend-unavailable refusal. Gated — see below. |

The classifier constructs `CREATE INDEX CONCURRENTLY` and other safer sequences, and `migrate`
executes them through `pkg/executor`'s sequence executor under the autocommit-each-step
contract (brief steps bounded like an optimistic attempt, the validation scan and concurrent
builds under their own budgets). A substituted `DETACH PARTITION CONCURRENTLY` runs as its
own step kind on a dedicated session under the brief budgets, and finishes a partition an
earlier run left detach-pending; on a table with a `DEFAULT` partition, which PostgreSQL
refuses it for, the whole-sequence admission refuses it from the catalog before anything
executes. The other one-step `CONCURRENTLY` rewrites the classifier emits (`DROP INDEX`,
`REINDEX`) are not driven: the imperative statement gate of `migrate --alter` refuses them
with the safer-idiom pointer, which `migrate` reports as a refusal verdict, not an
operational error. When the
planner says a safer sequence is required but cannot construct one, `migrate` refuses
(`not-native-safe-rewrite-required`) rather than run the blocking form the plan itself
flagged.

### The `--force` gate

`--force` is deliberately high-friction:

1. Require an **explicit typed acknowledgement**: the flag's value must name the resolved
   schema-qualified target table exactly — the operator names the relation whose lock they are
   accepting. A mismatch is a usage error; nothing executes.
2. Still run under `lock_timeout` / `statement_timeout` budgets and the table-size guard —
   force overrides the *routing*, never the executor's protections. There is no opt-out:
   force means "run my statement", not "remove every guardrail".
3. **Log the override** unconditionally (warn-level, not gated by `--debug`) and record it
   machine-readably in the verdict's `forced` field for audit.
4. Planner refusals (no known safe path) and unsupported statement kinds are **not** forceable —
   there is nothing bounded to acknowledge.

What `--force` changes depends on how the statement routed:

| Routing decision | Without `--force` | With `--force SCHEMA.TABLE` |
| --- | --- | --- |
| Execute, safer sequence substituted (e.g. `CREATE INDEX` → `CONCURRENTLY`) | runs the safer sequence | runs the submitted form as one blind bounded attempt |
| Execute, submitted form already safe | runs it | runs it; nothing to override, so the verdict does not record `forced` |
| Execute on copy-and-swap (a table rewrite) | runs through the shadow table when `--copy-and-swap` opens the preview route; refused otherwise | runs the submitted form natively as one blind bounded attempt, not through the shadow table |
| `rewrite-required` (e.g. `RENAME COLUMN`, `RENAME TO`) | refused with guidance, nothing executed, exit 2 | runs the submitted form as one blind bounded attempt |
| `backend-unavailable` | refused, nothing executed, exit 2 | runs the submitted form as one blind bounded attempt |
| Planner refusal (e.g. `RENAME CONSTRAINT`, `EXCLUDE`) | refused, nothing executed, exit 2 | still refused, exit 2; a matching acknowledgement changes nothing and the verdict does not record `forced` |

Every forced attempt stays under the `--max-table-size` guard (default 1 GiB): on a larger table
it is refused as `not-native-safe-table-too-large` and nothing runs, so forcing a rename of a large
table also needs that threshold raised. `--force` cannot be combined with `--dry-run`.

The acknowledgement is compared with the statement's target table after an unqualified name is
resolved against the session's `search_path`, so it is always schema-qualified:
`ALTER TABLE users RENAME COLUMN name TO full_name` on a `public.users` table needs
`--force public.users`, and `--force users` is a mismatch. The rule is that the operator names
the table whose lock they are accepting, which is the one that exists now: for `ALTER TABLE
users RENAME TO accounts` that is `public.users`, not the new name. Naming the new name is a
mismatch even if a separate `public.accounts` table already exists, so a typo or a wrong guess
cannot run the rename by accident. Because
the value must match each statement's own table, the override is per table, not a global
switch. A mismatch exits 1 with no verdict and nothing executed. `--force` cannot be combined
with `--dry-run` (the dry run reports the unforced plan) or `--accept-blocking` (a statement
reaches one decision and one acknowledgement names it), and the declarative `--desired` path
rejects it.

Force exists for the rare legitimate case (e.g. a maintenance window where the table is known
idle and a plain rewrite is acceptable); it is an escape hatch, not a shortcut, consistent with
*decisions, not options*.

## Copy-and-swap executor: lifecycle

> This section details the **copy-and-swap executor** (`pkg/schemachange` `Runner`), the
> in-house heavy strategy for genuine table rewrites, in preview behind `--copy-and-swap`
> ([running a copy-and-swap](copy-and-swap.md)). The `native` and `expand/contract`
> executors are described in the architecture section and in
> [high-level-design.md § execution patterns](high-level-design.md#the-execution-patterns-and-when-each-is-chosen).
> The per-primitive **Spirit (MySQL) →
> PostgreSQL mapping** this executor is built on lives in
> [mysql-vs-postgresql.md § primitive mapping](mysql-vs-postgresql.md#copy-and-swap-executor-spirit-mysql--postgresql-primitive-mapping).

```
+----------------------------------------------------------------------+
| 1. Parse ALTER. If it maps to a SAFE native pattern                   |
|    (CONCURRENTLY / NOT VALID+VALIDATE / fast-default / USING INDEX /  |
|     binary-coercible type change) -> run it directly. Done.           |
|    (= Spirit's "attempt INSTANT/INPLACE")                             |
+----------------------------------------------------------------------+
                              | otherwise (table rewrite needed)
                              v
+--------------+  +-------------------+  +------------------+  +---------------+
| 2. Create    |  | 3. Start CDC:     |  | 4. Chunked copy  |  | 5. Drain CDC  |
| shadow table |->| logical slot      |->| source->shadow,  |->| backlog +     |
| w/ new schema|  | (snapshot LSN) +  |  | N parallel       |  | checksum gate |
|              |  | buffer changes    |  | workers, dynamic |  | (correctness) |
|              |  | from snapshot LSN |  | chunk sizing     |  |               |
+--------------+  +-------------------+  +------------------+  +-------+-------+
                                                                      v
                                        +-------------------------------------+
                                        | 6. Cutover (one transaction):       |
                                        |   SET lock_timeout                  |
                                        |   LOCK src ACCESS EXCLUSIVE         |
                                        |   final CDC drain                   |
                                        |   RENAME swap + sequence handoff    |
                                        |   COMMIT                            |
                                        |   then: drop slot, drop old table   |
                                        |   unless --keep-old                 |
                                        +-------------------------------------+
```

Key correctness gate (same as Spirit): the **checksum must pass before cutover**. v1 proceeds to
cutover when the gate passes; deferred cutover is out of scope (see
[D10](copy-and-swap-design.md#d10--cut-over-as-soon-as-the-gate-passes)). The swap transaction
step by step is in
[copy-and-swap-design.md](copy-and-swap-design.md#cutover-transaction-step-by-step).

## Copy and apply ordering (the core correctness subtlety)

The copier and the applier write the **same shadow rows concurrently**, and their interleaving —
not the decoding, not the SQL — is where a copy-and-swap engine is most likely to be silently
wrong. This is where Spirit/gh-ost carry their most delicate logic, and the protocol must be
specified and tested explicitly
(build-plan Phase 6), not left
implicit in the implementation. The races to design against:

- **Stale-image overwrite.** A chunk read from the source at time T₁ lands in the shadow *after*
  the applier already applied a newer captured change for the same row. If the copier overwrites,
  the shadow regresses to the older image.
- **Ghost-row resurrection.** The copier reads a row, the applier applies that row's `DELETE`,
  then the chunk insert lands — re-inserting a row that no longer exists on the source.
- **Reconciliation is kept out of the race.** The checksum recopy pass after
  [slot loss](#failover-during-migration-what-survives-and-what-doesnt) re-copies divergent
  chunks by deleting and re-inserting their rows, which does overwrite; it runs after the new
  slot exists and before its stream is applied, with no applier writing the shadow. A source
  write that lands inside the pass is not reread and not recopied twice: the new slot captured
  it, and the stream applies it once the pass is over, in order. The pass therefore mints no
  proof; the next checksum pass does.

The invariants that resolve them (Spirit's model, translated):

- **The copier never overwrites**: chunks land with `INSERT … ON CONFLICT (pk) DO NOTHING`, so a
  newer applied image is never regressed (the `INSERT IGNORE` analog).
- **The applier always overwrites**: captured changes land with
  `INSERT … ON CONFLICT (pk) DO UPDATE` plus explicit `DELETE` handling (the `REPLACE INTO`
  analog), keyed by PK and deduplicated to the latest image per key before each flush.
- **The watermark orders the two**: captured changes for PK ranges the copier has already passed
  are applied; changes *above* the copier's watermark can be discarded for a monotonic integer PK
  (the copier will read the current row anyway — the high-watermark optimization). The judgement
  is per key: an UPDATE that moved the primary key (`ChangeEvent.OldKey` set) is a deletion of
  the old key plus an image of the new key, so a deletion below the watermark is applied even
  when the new key above it is discarded. Composite and non-memory-comparable PKs need a queue
  mode and are refused in v1.
- **Deletes must not be lost to an in-flight chunk**: a delete for a key inside a chunk that is
  currently being copied must be re-applied *after* that chunk lands (tombstone retention until
  the covering chunk completes), or chunk copy and backlog flush must be mutually excluded per
  overlapping key range. v1 takes the mutual-exclusion form for every buffered change, not only
  deletes, because the unique-key fallback reads the shadow row to complete unchanged-TOAST
  markers ([copy-and-swap D13](copy-and-swap-design.md#d13--recover-unique-secondary-key-moves-batch-wide)).

The **mandatory checksum remains the backstop, not the mechanism** — it catches a protocol bug
before cutover, but the protocol must converge without it. The precise rule set (flush scheduling,
chunk boundaries, and tombstone lifetime) is an executor deliverable with a dedicated convergence
test per race above. Trigger capture has its own analog of this race — see
[change-capture-tradeoff.md](change-capture-tradeoff.md#does-either-approach-let-us-drop-the-checksum-or-the-checkpoint);
this section is the logical-decoding counterpart.

## Coverage and limitations (does this cover every PostgreSQL deployment?)

**No — and no single tool does.** The one-line pitch ("multi-threaded chunked copy +
log-based CDC + checksum-gated atomic cutover + checkpoint/resume, Aurora-aware")
describes the *happy-path mechanism*, not universal coverage of every PostgreSQL
deployment topology, configuration, and schema shape. Being explicit about the supported
matrix is part of the "decisions, not options" philosophy.

### Deployment topologies

| Topology | v1 support | Notes |
| --- | --- | --- |
| Aurora PostgreSQL provisioned (1 writer + N readers) | ✅ Primary target | Logical decoding runs against the **writer** endpoint |
| Aurora Serverless v2 | ✅ With caveats | Logical replication supported; heavy copy can drive ACU scaling/cost; pin min ACUs |
| Aurora Serverless v1 | ❌ | Logical replication not available; deprecated |
| Aurora Global Database | ⚠️ Writer region only | Slots exist only on the primary region writer; a region failover invalidates the slot → resume not possible across regions |
| RDS PostgreSQL (non-Aurora) | ✅ Bonus | Same engine + `rds.logical_replication`; the engine should work unmodified |
| Self-managed / community PostgreSQL | ✅ | Same engine; `wal_level = logical` and a role with the `REPLICATION` attribute replace the RDS parameter and `rds_replication` role (see [engine-role.md](engine-role.md)) |
| RDS Proxy in front of the cluster | ⚠️ | The **replication** connection must go **direct** to the instance endpoint, not through the proxy (proxy doesn't support the replication protocol / pinning) |
| Babelfish (TDS/SQL-Server surface) | ❌ | Out of scope |
| Blue/Green Deployments | ⚠️ | Conceptually overlapping; running both at once needs care around slots/triggers |

### Configuration / privilege preconditions

| Precondition | Required for | If absent |
| --- | --- | --- |
| `rds.logical_replication = 1` (static → reboot) ⇒ `wal_level = logical` | logical-decoding CDC path | Typed refusal (`copy-and-swap-logical-decoding-unavailable`) unless the run blocks the table's writes instead (`--block-writes`, offline mode); trigger capture is deferred |
| `rds_replication` role granted (Aurora gives no `SUPERUSER`) | creating slot / starting replication | Request the grant; trigger capture is deferred |
| Owning-role membership + schema `CREATE` (the tiered [engine-role contract](engine-role.md)) | all owner-gated DDL: in-place `ALTER`, index builds, shadow table / triggers / swap | Preflight refuses, naming the missing `GRANT` |
| `max_replication_slots` / `max_wal_senders` headroom | concurrent migrations | Serialize migrations |
| `REPLICA IDENTITY` = PK (default) or `FULL` | correct UPDATE/DELETE capture; unchanged-TOAST columns | v1 requires a PK, so default identity suffices |

### Schema shapes

| Schema feature | v1 | Notes |
| --- | --- | --- |
| Single-column integer/`bigint`/`identity` PK | ✅ Fast path | Best watermark + chunking |
| Composite or `uuid`/`text` PK | ❌ v1 | Queue-mode apply is deferred |
| **No** primary key / no unique-not-null key | ❌ | Required, same constraint as Spirit |
| Foreign keys **referencing** the table or **leaving** it | ❌ v1 (preflight refusal) | Both are bound to the table's OID and would follow the retained old table through the swap; FKs must be re-pointed at cutover — defer to v2 |
| Triggers on the table | ❌ v1 | Must be recreated on the shadow with correct ordering |
| Views defined on the table | ❌ v1 | PostgreSQL binds a view to the table's **OID**, not its name — after the rename-swap the view silently follows the renamed *old* table. Refuse in v1 (pg_repack avoids this only by swapping relfilenodes under one OID; recreating views inside the cutover txn is later work) |
| Table is in a logical **publication** | ❌ v1 (preflight refusal) | Publication membership is also OID-bound; after the swap, downstream consumers (DMS, CDC pipelines) silently stop receiving the real table's changes |
| `STORED` generated columns | ⚠️ | Copy must omit them and let them recompute; checksum must account for them |
| Partitioned (declarative) tables | ❌ v1 | Root vs leaf publication, `publish_via_partition_root`, per-partition swap — complex |
| Large objects (`pg_largeobject`) | ❌ | Not represented in table-level logical decoding |
| Exotic types / domains / non-deterministic collations | ⚠️ | Must produce a deterministic checksum on both source and shadow |

### Operational caveats

- **Unchanged-TOAST on UPDATE**: under either admitted replica identity (`DEFAULT` or `FULL`), an `UPDATE` that
  doesn't touch a TOASTed column emits an unchanged-TOAST marker in place of that column's value.
  The applier carries the stored value forward with a column-wise UPDATE
  ([D6](copy-and-swap-design.md#d6--preserve-omitted-toast-values), CO-8); `REPLICA IDENTITY
  FULL` is not a remedy — it enlarges only the old tuple and leaves the marker in place — and the
  engine never changes the user's replica identity. The checksum is the backstop, not the
  mechanism.
- **No DDL during migration**: logical decoding does not stream DDL. Concurrent schema
  changes to the source mid-migration are unsupported and must be blocked.
- **Multi-TB tables**: a multi-day copy means the slot retains WAL for the whole window →
  disk/lag risk (see risks below).
- **Multi-statement / multi-table atomic changes**: out of v1 scope.
- **Shadow-table fidelity beyond columns**: the shadow must explicitly replicate the source's
  **owner, GRANTs/ACLs, row-level-security policies, comments, storage parameters, replica
  identity, and each constraint's `NOT VALID` state** — none of which comes along by creating a
  table with the right columns, and `LIKE … INCLUDING ALL` silently validates a `NOT VALID`
  constraint ([D2](copy-and-swap-design.md#d2--build-indexes-and-constraints-up-front)). Miss the grants and
  application roles **lose access at the instant of cutover**. The cutover refuses to swap until
  this fidelity checklist passes; OID-bound dependents (views, publications) are refused up
  front in v1 (see the schema-shape matrix above). The shadow's column definition itself comes
  from [execute-and-introspect](#how-the-planner-understands-ddl-decided) against the empty
  shadow, not from AST transformation of the user's `ALTER`.

### What "Aurora-aware" actually means here

Aurora-specific handling (throttle on replication **slot** lag — reader replica-lag throttling is
deferred, [D12](copy-and-swap-design.md#d12--throttle-by-chunk-time-and-slot-lag); RDS CA bundle for TLS, `lock_timeout` with bounded retry to bound the cutover lock — the cutover never terminates other sessions; `dbconn.TerminateBlockers` is there for a library caller that chooses to evict the backends blocking a waiting session — awareness of
the writer/reader split) — **not** a claim that every Aurora edition/topology above is
covered. The unsupported rows are explicit non-goals for v1.

## Table requirements and unsupported operations (PostgreSQL analogs)

Spirit publishes a short, deliberate list of things it **requires** of a table and things it
**refuses to do** (see [its README](https://github.com/block/spirit#unsupported-features) and
[the PostgreSQL primitive mapping](mysql-vs-postgresql.md#copy-and-swap-executor-spirit-mysql--postgresql-primitive-mapping)). These are not arbitrary —
each maps to a property the copy/CDC/cutover machinery depends on. Below is the faithful
translation of each constraint to PostgreSQL, **with the Postgres-specific reason**
(not just "because Spirit does it"). The coverage matrix above states *what* is supported;
this section states *why* and pins the analog to the underlying primitive.

### Table-shape requirements (preconditions to even start)

| Spirit (MySQL) requirement | PostgreSQL analog (v1) | Postgres-specific reason |
| --- | --- | --- |
| Table **must have a PRIMARY KEY** | Require a non-deferrable PK; a `NOT NULL` `UNIQUE` key does not stand in for one (`copy-and-swap-pk-unsupported`) | Chunking needs a deterministic, range-scannable key to slice `WHERE pk BETWEEN …`; the applier needs a stable conflict target for `INSERT … ON CONFLICT (pk) DO UPDATE`; resume needs a watermark. No PK ⇒ would need `REPLICA IDENTITY FULL`, full-row matching on apply/delete, and a synthetic `ctid`-based chunker (unstable across `VACUUM`/rewrite) — unsafe for v1. |
| PK should ideally be a single memory-comparable integer | Require a single-column `smallint`/`integer`/`bigint` PK in v1 | The high-watermark optimization (discard captured changes above the copier's position) and the optimistic chunker rely on a monotonic, cheaply-comparable key. Composite, `uuid`, and text keys require the deferred queue path. |
| `binlog_row_image=FULL` (full before/after image) | `REPLICA IDENTITY` = PK (default) is enough for v1; `FULL` only if no PK | PG only logs the replica-identity columns for `UPDATE`/`DELETE` by default; that is sufficient when a PK exists. The **unchanged-TOAST** wrinkle (a TOASTed column not in the update isn't streamed) is the PG-specific gotcha the applier must handle. |

### Unsupported / refused operations (mirror Spirit's blocklist)

| Spirit refuses | pg-sprite v1 stance | Postgres-specific reason |
| --- | --- | --- |
| **ALTER / DROP PRIMARY KEY** | Refuse — PK must be unchanged by the migration | The PK is simultaneously the chunk key, the CDC conflict target, and the resume watermark. Changing it mid-flight breaks all three. **Route decision:** a PK *change* is done as a separate expand/contract schema change. SchemaBot's [direct-execution doc](https://github.com/block/schemabot/blob/main/docs/direct-execution.md) calls small-table PK reshape its canonical direct-execution case — a legitimate answer on MySQL, deliberately **not** ours on PostgreSQL, where the native route holds `ACCESS EXCLUSIVE` and blocks reads (see [schemabot-integration.md § execution-mode verdicts](schemabot-integration.md#execution-mode-verdicts-and-direct-execution)). |
| **FOREIGN KEYS or TRIGGERS on the migrated table** | Refuse in v1 | Inbound FKs (other tables referencing this one) must be re-pointed at cutover under the `ACCESS EXCLUSIVE` window — error-prone and lengthens the lock. Triggers/rules on the source would also have to be recreated on the shadow with exact firing order, and could fire during the copy. Both are deferred, same as Spirit. |
| **RENAME column** | Not a copy-and-swap concern — a column or table rename never reaches the shadow table | Spirit guards `RENAME c1 TO n1, ADD COLUMN c1` because MySQL lets one `ALTER TABLE` carry both and its copier maps old names to new. PostgreSQL parses a rename as its own statement (`RenameStmt`) and the front door admits one statement, so that shape cannot be submitted; the planner routes every column or table rename native, primary key or not, because no copy means no chunk key to remap (pinned by `pkg/planner/planner_rename_test.go`). The route only matters under `--force`: without it the rename is refused as `rewrite-required`, because the hazard it carries is to the application — see [`app-breaking-rename`](postgres-online-ddl-reference.md#app-breaking-rename) and its [lint error](lint-report.md#codes-code). A forced rename still takes a brief `ACCESS EXCLUSIVE` that queues behind open transactions ([lock queue](postgres-online-ddl-reference.md#why-ddl-is-dangerous-the-lock-queue)). |
| **Lossy conversions** (shorten `VARCHAR` below longest value, add `NOT NULL` w/o default, add `UNIQUE` on non-unique data) | Refuse; require the data be fixed first | These can fail or truncate *during the copy or the constraint validation*, after work is spent. PG surfaces them as `VALIDATE CONSTRAINT` / cast failures; better to reject up front. |
| Read-replica `<10s` lag fidelity | Not a goal | Like Spirit, the engine prioritizes copy throughput; it observes reader/slot lag only to throttle and protect DR, not to guarantee replica freshness. |

### Plan-time prerequisite: execute-and-introspect workspace

Copy-and-swap requires no durable scratch database and no `CREATEDB` grant. Under the table
owner's role, the executor creates the real empty shadow in the source schema and applies the
gated `ALTER TABLE` there. PostgreSQL therefore supplies semantic validation and the resulting
catalog shape without transforming the user's DDL. See the authoritative
[D1 decision](copy-and-swap-design.md#d1--no-durable-scratch-database).

`pkg/schemadiff` computes the after-schema checkpoint fingerprint by materializing desired state
inside a single always-rolled-back transaction in the target database, in a randomly named
transaction-scoped schema (`pgsprite_scratch_<random>`). This is the existing declarative-diff
mechanism: it preserves server-version, extension, and default parity and leaves no footprint.
The desired DDL executes in that transaction, so the role needs `CREATE` on the target database.

### Postgres-only preconditions Spirit has no analog for

These have **no MySQL counterpart** but are hard requirements for the logical-decoding path:

- **`rds.logical_replication = 1`** (⇒ `wal_level = logical`); static, needs a reboot. Without
  it preflight refuses the copy-and-swap route (`copy-and-swap-logical-decoding-unavailable`)
  unless the run blocks the table's writes for its length instead (`--block-writes`, offline
  mode); trigger capture is the documented, deferred alternative
  ([D15](copy-and-swap-design.md#d15--capture-changes-with-pgoutput)).
- **`rds_replication` role** (Aurora grants no `SUPERUSER`) to create the slot and start
  replication.
- **Replication-slot / `max_wal_senders` headroom**, and the slot must be on the **writer**
  (and reached **directly**, not via RDS Proxy).
- **No concurrent DDL on the source** during the migration — logical decoding does not stream
  DDL, so a mid-flight schema change to the source is unsupported.

> Net: the v1 supported surface is intentionally close to Spirit's — *single table, has a PK,
> no FKs/triggers, no PK change, no lossy change* — with the Postgres-specific additions of
> logical-replication enablement, slot/role privileges, and the unchanged-TOAST handling.

## Illustrative component layout (existing and planned)

> We intend to mirror Spirit's **design philosophy** (see
> [Design decisions inherited from Spirit](#design-decisions-inherited-from-spirit-safety-over-speed)),
> **not** its package layout. The front-end, native, and copy-and-swap packages exist; the
> `Executor` interface is the one planned piece.

```
cmd/pg-sprite/        -> binary entry point
internal/cli/         -> CLI (migrate, pull, diff, fmt, lint, suggest, capabilities, status) - Kong, like Spirit

Front end and native execution:
pkg/statement/        -> Wasm go-pgquery boundary + typed operation descriptors and rewrites
pkg/schemadiff/       -> execute-and-introspect desired state + live introspection + ordered diff
pkg/planner/          -> classify each operation and construct safer native SQL
pkg/router/           -> assign classified statements to available backends
pkg/plan/             -> versioned machine-readable dry-run plan report (both front doors)
pkg/lint/             -> offline typed lint findings (errors refuse, warnings advise)
pkg/suggest/          -> offline advisory rewrites with typed caveats
pkg/diffplan/         -> declarative front door as a library: desired schema -> routed plan
pkg/migrate/          -> imperative front door as a library + desired-state execution loop
pkg/executor/         -> native backend: bounded optimistic attempt, concurrent index build
                         and recovery, safer-sequence runner, greenfield create, accepted-blocking
pkg/progress/         -> pollable progress snapshots (the executors' observation seam)
pkg/dbconn/           -> bounded database connections
pkg/preflight/        -> schema-change preflight checks
pkg/verdict/          -> typed outcomes, refusal classes, exit codes
pkg/refusal/          -> the routing classes every typed refusal cause answers in
pkg/capabilities/     -> embedded, validated support matrix

Copy-and-swap (preview):
pkg/decode/           -> logical-decoding stream, slot lifecycle, slot-lag ceiling
pkg/copier/           -> PK-range chunker, chunk-time sizing, slot-lag pacing, parallel chunked copy
pkg/internal/chunksql/ -> the chunk insert statement the copier and the checksum repair share
pkg/applier/          -> captured-change buffer, flush, catch-up loop
pkg/checksum/         -> chunked verification, divergence policy, cutover proofs
pkg/checkpoint/       -> durable resume state, orphan-slot reaper
pkg/schemachange/     -> shadow build, runner, cutover gate and swap, slot-loss reconcile

Planned:
Executor              -> Plan/Execute/Status/Abort backend interface
(replica-lag throttling is deferred, D12)
```

## Library choices (Go)

- **`pgx/v5`** — Postgres driver + connection pool; also exposes the low-level
  `pgconn`/`pglogrepl` building blocks for logical replication.
- **`github.com/jackc/pglogrepl`** — start replication, parse `pgoutput`/`wal2json`
  messages, send standby status (LSN flush) updates. This is the binlog-syncer analog.
- **`github.com/wasilibs/go-pgquery`** — parse `ALTER`/`CREATE TABLE` with the actual Postgres
  grammar (`libpg_query` compiled to Wasm, executed by wazero: pure-Go builds, parser crashes
  contained). Analog of Spirit's TiDB parser. The cgo `github.com/pganalyze/pg_query_go/v6` is
  the API-compatible escape hatch (see
  [How the planner understands DDL](#how-the-planner-understands-ddl-decided)).
- **In-house `pkg/schemadiff`** — declarative execute-and-introspect, live-catalog introspection,
  and dependency-ordered plan emission; `stripe/pg-schema-diff` is not used.
- **`github.com/alecthomas/kong`** — CLI, same as Spirit.

## Design decisions inherited from Spirit (safety over speed)

> The full, categorized list lives in
> [design-principles.md](design-principles.md). The decisions below are the concrete
> v1 engineering choices that follow from those principles.

- **Primary key required**; PK cannot be changed by the migration (v1).
- **No FKs / triggers on the migrated table** in v1 (Postgres FKs that reference the table
  being swapped require careful re-pointing — defer to v2).
- **Checksum is mandatory and cannot be skipped** — it is the cutover correctness gate.
- **Dynamic chunking by target time** (default ~500ms), not a fixed row count.
- **Checkpoint/resume**: persist `{last copied PK watermark, slot name, confirmed LSN}` so an
  interrupted migration resumes with ~1 minute of lost work. (Postgres-specific risk: the
  slot must survive; see the later-phase decisions.)

## Postgres-specific risks to design around

The risks — **common to any copy-and-swap**, **logical-decoding-specific**, and
**trigger-specific** — are recorded with the decisions that mitigate them: the copy-and-swap
engine's in [copy-and-swap-design.md](copy-and-swap-design.md), and the logical-decoding versus
trigger trade-offs in [change-capture-tradeoff.md](change-capture-tradeoff.md). The two most
design-shaping ones,
**slot loss on failover** and the reconcile-don't-recopy recovery it forces, are detailed below
because they drive the checkpoint/resume state machine.

## Failover during migration: what survives and what doesn't

> **Short answer to "does a failover mean we resume from scratch?": no for the bulk copy, but
> yes for the logical-decoding catch-up state — on Aurora a failover can cost the slot, and with
> it the incremental progress, forcing a reconciliation pass (not necessarily a full re-copy).**

A copy-and-swap migration has two kinds of progress, and they have very different durability:

| State | Where it lives | Survives Aurora failover? |
| --- | --- | --- |
| **Copied-PK watermark** (how far the bulk copy got) | the engine's durable checkpoint store | ✅ yes — it's our own data |
| **Shadow table contents** | a regular table | ✅ yes — replicated by Aurora storage |
| **Logical slot + `confirmed_flush_lsn`** (CDC position) | the writer's replication slot | ⚠️ **not guaranteed** — see [D11](copy-and-swap-design.md#d11--bound-and-reap-logical-decoding-state) |
| **In-flight decode buffer / un-applied changes** | engine memory | ❌ no |

The trap: the slot's LSN is what makes the shadow *trustworthy*. If the slot is lost, you cannot
simply create a new slot and continue — a fresh slot starts at the **current** LSN, leaving a
**gap** of changes between the old `confirmed_flush_lsn` and the new slot, so the shadow is now
silently diverged from the source. So on slot loss the engine has three honest options, in order
of preference:

1. **Reconcile, don't re-copy (preferred).** Keep the shadow and the durable copy watermark,
   create a new slot at the current LSN, then run **one checksum pass under the `recopy` policy**
   at or below the watermark (re-sync only the chunks that differ, without rereading them, since
   the new slot already carries any write that lands after the recopy) before resuming CDC from
   the new slot. This salvages days of bulk-copy work; the cost is one comparison sweep, bounded
   by *checksum* cost, not *copy* cost. The mandatory checksum gate that follows is the proof the
   recopy pass does not mint. This is `pkg/schemachange` `Reconciler.Reconcile` (ST-4).
2. **Restart from scratch.** New slot + new snapshot + full re-copy. Always correct, but throws
   away all progress; acceptable only for small tables.
3. **Don't use logical decoding here.** Trigger capture is the documented future alternative for
   clusters where failover risk during a long-running schema change is unacceptable; it is not
   built in v1.

Design implications the rest of the system must honour:
- **Model slot loss as a first-class state transition** in checkpoint/resume (build-plan
  Phase 8), distinct
  from a process crash (where the slot *does* survive and we resume cleanly).
- **Detect it:** watch for the slot disappearing / becoming inactive and for writer-identity
  changes, and enter reconcile mode rather than blindly continuing.
- **Bound the blast radius:** the slot-lag ceiling and the name-prefixed reaper
  ([D11](copy-and-swap-design.md#d11--bound-and-reap-logical-decoding-state)) must also clean up
  the *orphaned* slot a failover can strand on the demoted instance.
- **Make the trade explicit to the operator:** on logical-decoding clusters, a long schema change
  is exposed to failover/maintenance windows; the deferred trigger path is the robustness escape
  hatch.

## Decisions for later execution phases

The parser (`wasilibs/go-pgquery`), declarative diff engine (in-house `pkg/schemadiff`), and
execute-and-introspect mechanism are decided and implemented. The copy-and-swap decisions are
recorded in [copy-and-swap-design.md](copy-and-swap-design.md); later topics remain here for
context.

### 1. CDC mechanism — logical decoding with trigger fallback

**Decided for v1:** logical decoding through pgoutput is the implemented path; trigger capture is
deferred. See [D15](copy-and-swap-design.md#d15--capture-changes-with-pgoutput).

- **Logical decoding** (recommended primary): faithful Spirit port, **no synchronous write
  overhead** on the source; this is what makes the tool better than pg_osc. Costs: needs
  `rds.logical_replication=1` (reboot), a slot (WAL-retention risk), `REPLICA IDENTITY`, and the
  failover/TOAST/DDL wrinkles in the
  [side-by-side comparison](change-capture-tradeoff.md#side-by-side-comparison).
- **Triggers** (pg_osc style): no parameter/reboot, works anywhere; **survives failover** (the
  queue table is ordinary data). The cost is not just write amplification: capture lives **inside
  the write path**, so a trigger error can abort the application's write (an availability coupling),
  and writes made under `session_replication_role = replica` silently bypass capture. It is the
  robustness escape hatch for clusters that can't enable logical replication or can't accept
  [slot loss on failover](#failover-during-migration-what-survives-and-what-doesnt) during a
  multi-day migration — not a strictly-safer option.
- **Decision:** v1 uses **logical decoding**. Trigger-based capture remains the documented,
  first-class future robustness alternative, not a v1 implementation. The full comparison
  (overhead, failover survival, and why neither lets us drop the checksum) is in
  [change-capture-tradeoff.md](change-capture-tradeoff.md).

### 2. Scope of v1

**Decided:** the exact operation and table-shape boundary, including typed refusal reasons, is in
[the v1 scope table](copy-and-swap-design.md#v1-scope).

The initial targets are rewrite-requiring `ALTER COLUMN TYPE`, volatile-default `ADD COLUMN`, and
`STORED` generated-column addition. The engine carries the first today; the other two route to
copy-and-swap and are refused `backend-unavailable` ([capabilities.md](capabilities.md)). The
classifier continues to route natively safe operations to direct DDL.

Both the declarative and imperative front ends exist and share classify → route, matching the
[README § the decided shape](README.md#the-decided-shape),
[high-level-design](high-level-design.md#two-front-ends-declarative-and-imperative), and
build-plan Phase 2. Declarative performs introspection, diff, and ordering; the imperative
`--alter` path uses the same classifier with the diff step skipped. Phase 3 makes their classified
routes drive native execution.

### 3. Repo location / language

Go (reuse `pgx` + `pglogrepl` + `go-pgquery`; matches Spirit's language and idioms). Fresh
standalone repo — this repository.

### 4. Expand/contract (pgroll) as a second execution backend

Whether to ship the engine as a **planner + pluggable executors** (see
[Architecture](#architecture-decoupled-planner-router-and-executors)) so prod-critical
breaking changes can route to pgroll's reversible expand/contract pattern while heavy physical
rewrites use copy-and-swap.

- **Recommendation:** yes in principle — add the planned `Executor` interface — but
  **defer the pgroll backend itself** past v1. The differentiated, currently-missing
  capability is the log-based copy-and-swap executor; pgroll already exists and can be used
  directly today. Adding it as a backend is mostly about a unified planner/UX, not new
  capability.
- **Open sub-questions:** wrap pgroll as a Go library vs subprocess; how to unify the
  one-shot vs start/complete/rollback lifecycles under one `status`; and the default routing
  policy (auto-route vs explicit `--strategy`) given "decisions, not options".

### 5. Declarative diff engine (decided)

The engine uses in-house `pkg/schemadiff`, not `stripe/pg-schema-diff`. Desired DDL crosses the
`pkg/statement` parse boundary for admission and scoping, then executes in a transaction-scoped
scratch schema. Catalog introspection produces the normalized desired model; live-catalog
introspection and an ordered declarative diff complete the plan.


## Next step

Phases 1 and 2.1–2.5, including the CLI front ends, classifier, router, declarative diff,
versioned plan report, offline lint, and suggest, are implemented. Phase 3 native execution is
implemented: the `CREATE INDEX CONCURRENTLY` execution
path exists in `pkg/executor` — session-scoped, outside any transaction, under the CONCURRENTLY
wait policy (no per-lock timeout, one overall deadline), with invalid-index detection that
fails closed into a typed, state-specific outcome, and a separate recovery
(`RebuildAbandonedIndex`) that removes an abandoned entry only under a bounded
`SHARE UPDATE EXCLUSIVE` table lock, renamed to and dropped by its catalog identity — the
build itself never drops, since a name-based drop cannot prove ownership; the operator
runbook is [invalid-index-recovery.md](invalid-index-recovery.md)). The CLI front door for the native
path is wired: `migrate` routes an admitted statement through classify → route, resolves an
unqualified table name once against the session's `search_path` and re-emits the qualified
statement (the library-level `ErrUnqualifiedTable` refusal stays; the CLI moves the
qualification burden off the user), substitutes and executes classifier-produced safer
sequences by default with the guarded `--force` escape hatch, and renders the typed outcomes.
At the library seam, each executor outcome maps to a stable string code
(`executor.OutcomeCode`), the same treatment `pkg/lint` gave its findings, so an orchestrator
embedding `pkg/executor` branches on one vocabulary; the CLI's verdict JSON carries the same
codes — an execution failure ends in a `failed` verdict (exit 1, distinct from the refusal
exit 2) with the code, the failed step, and the committed prefix in `executed_sql`, so
automation can distinguish nothing-committed from partial state left behind; an
operator-accepted blocking change that committed ends in an `executed-without-online-safety`
verdict (exit 3), the one case that is committed but not vouched for as online-safe
([the ladder](cli-output-examples.md#exit-codes)). Native execution
exposes a caller-owned `progress.Tracker`, which the front doors take as `migrate.Options.Progress`
and report every statement and copy-and-swap phase of the call to. Embedders run a blocking
call in their own bounded task and poll `Tracker.Progress(ctx)` (a build read can outlast `ctx`
by up to a minute; see [progress-report.md](progress-report.md)): sequence position and elapsed
time come from in-process state, while an active concurrent index build is read on demand from
`pg_stat_progress_create_index` by the build's backend PID. There is no background poller to
own or stop, and a missing progress-view row is represented as an inactive observation rather
than an error. The same snapshot carries the copy-and-swap run's row and byte counters, which the
copier, the catch-up, and the checksum pass fill as the tracker's `progress.WorkSource`.

The copy-and-swap backend — change capture (`pkg/decode`), copying (`pkg/copier`), applying
(`pkg/applier`), checksumming (`pkg/checksum`), durable resume (`pkg/checkpoint`), and the
orchestrated shadow build and cutover (`pkg/schemachange` `Runner`) — exists and is in preview
behind `--copy-and-swap` ([running a copy-and-swap](copy-and-swap.md)); it carries a
rewrite-requiring `ALTER COLUMN TYPE`. The continuous checker that runs `checksum` `Verifier.CheckLive` on
a loop is planned, and the other rewrite-class operations stay typed refusals until the engine
carries them ([capabilities.md](capabilities.md)).
