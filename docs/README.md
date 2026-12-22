# pg-sprite documentation

> **pg-sprite is the go-to engine for PostgreSQL schema changes: every change — from an
> instant `ADD COLUMN` to a full online table rewrite — planned deterministically, executed
> online with provable safety, and invisible to the applications it serves. It is the
> reliable PostgreSQL execution layer for a GitOps front-end like
> [SchemaBot](https://github.com/block/schemabot) — what
> [Spirit](https://github.com/block/spirit) is for MySQL.**

pg-sprite derives and combines the best practices of established tools rather than porting
any single one of them: [Spirit](https://github.com/block/spirit) (the copy-and-swap
lifecycle and operator model), [pg_osc](https://github.com/shayonj/pg-osc) and
[pg_repack](https://github.com/reorg/pg_repack) (the shadow-table and repack mechanics),
[pgroll](https://github.com/xataio/pgroll) (expand/contract execution), and
[pg-schema-diff](https://github.com/stripe/pg-schema-diff) (declarative diffing). On top of
what it mines, the engine adds the combination nothing ships for PostgreSQL today:
multi-threaded chunked copy, **log-based CDC** (logical decoding, not triggers), a
**checksum-gated atomic cutover**, and **checkpoint/resume** — Aurora-aware, not
Aurora-only. Why that combination is the product is [vision.md](vision.md); start there.

## Documents

| Doc | Contents |
| --- | --- |
| [vision.md](vision.md) | The **vision statement** — what pg-sprite is (the reliable execution engine under a GitOps front-end like [SchemaBot](https://github.com/block/schemabot), as [Spirit](https://github.com/block/spirit) is for MySQL) and what it deliberately is not. Five pillars, success criteria, and explicit non-goals. Start here for the why. |
| [architecture.md](architecture.md) | The **one-screen codebase map** — the three layers, the package map with build status, the copy-and-swap lifecycle, and where to read more. Start here for orientation. |
| [supabase.md](supabase.md) | Use pg-sprite with your Supabase app: connections, tested changes, and what comes next |
| [postgres-online-ddl-reference.md](postgres-online-ddl-reference.md) | The PostgreSQL equivalent of MySQL's [InnoDB Online DDL Operations](https://dev.mysql.com/doc/refman/8.4/en/innodb-online-ddl-operations.html) reference — the **three buckets** (catalog-only / full scan / full rewrite) MySQL's `ALGORITHM` states map to, then lock levels, rewrite/scan behaviour, and concurrent-DML safety per operation. |
| [binary-coercible-type-changes.md](binary-coercible-type-changes.md) | **Type changes without a rewrite** — how PostgreSQL decides whether `ALTER COLUMN TYPE` is a catalog relabel or a full rewrite (the structural test, never a data scan), the four shapes that skip the rewrite and why, the six categories of reason a rewrite is forced, the changes that look free but are not (shortening `varchar`, `numeric` scale, `char(n)` → `text`), what "no rewrite" still costs, how to check ahead of time, and the exact rules pg-sprite's `binary-coercible` verdict accepts. |
| [mysql-vs-postgresql.md](mysql-vs-postgresql.md) | The **MySQL ↔ PostgreSQL comparison reference** — how each engine expresses online DDL (`ALGORITHM=`/`LOCK=` vs per-operation idioms), the lock-mode → MDL mapping, **why DDL is dangerous** (the lock-queue pile-up, the same failure mode in both engines, and its mitigations), and the per-primitive [Spirit](https://github.com/block/spirit) (MySQL) → PostgreSQL translation the copy-and-swap executor is built on. |
| [spirit-process-comparison.md](spirit-process-comparison.md) | **Spirit vs pg-sprite, phase by phase** — the two copy-and-swap flows side by side (including pg-sprite's live and offline modes), which transactions and isolation levels each phase uses (the copier's one bounded transaction per chunk vs Spirit's client-side chunklets; Spirit's lock-coordinated `REPEATABLE READ` snapshot pool vs pg-sprite's one `REPEATABLE READ` snapshot per chunk), how each verifies and repairs, what pg-sprite ports from Spirit's lockless checksum, and the deliberate departures. Ideas with citations, never code. |
| [high-level-design.md](high-level-design.md) | The **high-level design** — the conceptual overview: the problem, the planner → router → executor philosophy, the execution patterns and when each is chosen, and coverage at a glance. No package/interface detail. Start here for the architecture. |
| [low-level-design.md](low-level-design.md) | The **low-level design** — the detailed engineering design: package layout, the `Executor` interface, library choices, copy-and-swap lifecycle internals, the full coverage matrix, table requirements, and the decisions remaining for later execution phases. Read this when designing the interfaces and packages. |
| [execute-and-introspect.md](execute-and-introspect.md) | **Why `diff` asks PostgreSQL** — a real `CREATE TABLE` next to what the catalog reads back (aliases expanded, implicit names, `SERIAL` wiring, added casts and parentheses, the PostgreSQL 18 `NOT NULL` constraints), how running the desired DDL in a rolled-back scratch schema avoids reimplementing those rules, the spellings the catalog does not fold and what `diff` reports for them, and what the approach requires: a writable connection, `CREATE` on the database, bounded timeouts. |
| [copy-and-swap-design.md](copy-and-swap-design.md) | The decided **copy-and-swap v1 design** — supported table shapes, shadow and checkpoint construction, copy/apply/checksum rules, slot lifecycle, cutover, and the package/proof-type map. |
| [partitioned-copy-swap-design.md](partitioned-copy-swap-design.md) | The proposed **copy-and-swap of a partitioned table** — a mirror shadow tree, a copy and change capture per partition, detecting partition maintenance during a run, the root-and-partition rename swap, the phases it needs (composite keys, outgoing foreign keys), and the PR plan. Not built. |
| [design-principles.md](design-principles.md) | The canonical **design principles** that govern the engine — safety over speed, decisions-not-options, classify-first, mandatory checksum gate, log-based CDC, and the PostgreSQL/Aurora-specific rules everything else traces back to. |
| [postgresql-version-support.md](postgresql-version-support.md) | The **PostgreSQL version matrix** — which PG majors pgroll, pg_osc, and pg_repack support, which majors Aurora still ships, the minimum PG version each native idiom needs, and the resulting decision to **pivot on PostgreSQL 14+** (validated 14 → 18). |
| [change-capture-tradeoff.md](change-capture-tradeoff.md) | The canonical **triggers vs logical-decoding** trade-off for copy-and-swap — overhead, failover survival, WAL risk, and whether either lets us drop the checksum/checkpoint (answer: keep the checksum; triggers simplify but don't remove the checkpoint). Any doc proposing logical decoding as the default points here. |
| [invariants.md](invariants.md) | The canonical **invariant registry** — testable runtime MUST-statements (correctness, locking, state/resume, refusals, orchestration), each with its enforcement point and source. Mined from this doc set plus [Spirit](https://github.com/block/spirit)'s stated safety invariants and [SchemaBot](https://github.com/block/schemabot)'s control-plane discipline; the build plan's phases carry per-invariant test obligations. |
| [tcb-model.md](tcb-model.md) | The **TCB model** — the trusted-computing-base partition of the engine: which components are the small trusted core that enforces the invariant registry vs the untrusted periphery, the never-trust-callers rule, domain types that make illegal states unrepresentable, the in-TCB engineering rules (from TigerBeetle TIGER_STYLE, s2n-tls, qmail, bitcoin-core), the verification ladder, and the per-side AI-assisted development policy. |
| [refusal-classes.md](refusal-classes.md) | The **refusal routing contract** — the five machine-readable classes above existing reasons, the owner vocabulary for work outside an online engine, the complete map keyed on typed causes where they exist and on sites where they do not, and the proof-type enforcement that makes an unclassified refusal unrepresentable. |
| [lock-budgeted-passthrough.md](lock-budgeted-passthrough.md) | The **lock-budgeted passthrough contract** — the explicit `--accept-blocking` acknowledgement, typed refusal eligibility, required engine-owned lock and statement budgets, marked verdict and exit code, interruption semantics, and orchestrator boundary. |
| [plan-report.md](plan-report.md) | The **plan report contract** — the versioned JSON shape both front doors emit for dry-run plans: fields, closed vocabularies, the fingerprint identity, required consumer behavior for unknown versions/values, and generated examples for each source (pinned by test). |
| [cli.md](cli.md) | **Use the CLI** — task by task: check DDL offline, preview and run a schema change, what the application's prepared statements see after a column change, understand a refusal, rewrite a table online, manage tables from schema files, follow a running change, and call the CLI from scripts and agents, each with captured output. Start here to use pg-sprite. |
| [pull.md](pull.md) | **Export an existing schema** — use `pull` to create one desired-state file per table, then prove the baseline round-trips with a zero-change `diff`. |
| [declarative-row-security.md](declarative-row-security.md) | **Declarative row security** — export a table's RLS settings and policies with `pull`, review differences with `diff`, apply them with `migrate --desired`, the current boundaries, and the remaining safety and execution work. |
| [atomic-row-security.md](atomic-row-security.md) | **Atomic row security changes** — the executor that converges one table's complete RLS definition in one transaction: the Go API, the execution contract, creating a missing table with its row security, and binding execution to reviewed SQL. |
| [copy-and-swap.md](copy-and-swap.md) | **Running a copy-and-swap** — the operator's guide: live or offline (`--block-writes`) and how to choose, what each run needs, `--free-disk`, the `--slot-lag-ceiling` a live run stops at, the cutover lock budget (`--cutover-attempts`, `--lock-timeout`) a reader-blocked cutover stops at with `budget-lock-exceeded`, and how to stop, resume, and start over. |
| [replication-slots.md](replication-slots.md) | **Replication slots** — what a live copy-and-swap's slot holds on the source database: WAL, the slot positions that pin it (`restart_lsn`, `confirmed_flush_lsn`, `catalog_xmin`), what PostgreSQL does when a slot holds too much, and how pg-sprite creates, keeps, and drops its slot; then the runbook: the operator's controls, checking a slot, what to do when a run stops at the slot lag ceiling, and how resuming, dropping the slot, and `--restart` differ. |
| [primary-keys.md](primary-keys.md) | **Choosing a primary key** — the key to give a new table (a `bigint` identity, with any UUID in a unique column), the key copy-and-swap needs and why, what a key's width and insert order cost in PostgreSQL, what a table without a primary key can and cannot run, and how to add a key to one online. |
| [cli-output-examples.md](cli-output-examples.md) | **CLI output examples** — one real, captured JSON output per shape the CLI produces: the plan report for every dry-run disposition (execute, safer-sequence substitution, copy-and-swap, rewrite-required, backend-unavailable, refusal, destructive), the execution verdicts, exit codes, the linter, diff, and capabilities — plus `pull`'s text report. |
| [safer-sequences.md](safer-sequences.md) | **Safer-sequence substitution** (the improve path) — how the planner replaces a native-but-blocking form with the ordered online sequence that reaches the same end state: a worked `ADD CONSTRAINT … UNIQUE` comparison (locking, failure modes, transactionality, cost), what the engine adds over running the idiom by hand, the substitutions made today, and the typed caveats. |
| [execution-model.md](execution-model.md) | The **execution model** — why safer sequences run autocommit-each-step with no wrapping transaction (PostgreSQL forbids it for the online forms), the **committed prefix** a mid-sequence failure leaves, how the verdict reports the boundary, and the per-sequence partial-failure contracts with their retry paths. Read this to answer "if a multi-step change fails halfway, what state is my table in?" |
| [optimistic-attempt.md](optimistic-attempt.md) | The **optimistic attempt and the table-size guard** — the full entry-to-exit map every statement walks (proven idiom, bounded attempt, rewrite refusal, forced override), which routes are size-checked and which are exempt (`Options.MaxTableSizeBytes`), why a bounded attempt is the right design on PostgreSQL specifically (no `ALGORITHM=INSTANT`, but transactional DDL), the wrong-guess timelines, and what peer tools do instead. |
| [table-usage.md](table-usage.md) | **Table usage evidence** — how pg-sprite reads whether a table was used inside a window from the statistics of the one server it is connected to (the writer), why reads served by replicas are not counted, and when the answer is unknown rather than idle. |
| [capabilities.md](capabilities.md) | The **canonical support matrix** — every operation and object type tiered as supported today / planned (typed refusal now) / out of scope by design, with reasons; how peers draw the same lines differently; why pg-sprite refuses instead of passing through. The one page for "does pg-sprite support X?". |
| [capabilities-contract.md](capabilities-contract.md) | The **machine-readable capabilities contract** — the authoritative YAML source, typed row schema, generated-Markdown boundary, embedded CLI JSON shape, versioning, refusal-class mapping, and regenerate-and-diff CI gate. Read this when changing how the support matrix is stored, rendered, or queried. |
| [limitations.md](limitations.md) | The **current limitations** — schema changes pg-sprite refuses today, why they are unsafe or unsupported, and where an operator must act outside the engine. |
| [lint-report.md](lint-report.md) | The **lint report contract** — the versioned JSON shape `pg-sprite lint` emits for offline CI gating: finding fields (verbatim SQL, line/column), the codes table, severities and exit behavior, the offline-conservatism rules, and how the contract versions relative to the plan report. |
| [suggest-report.md](suggest-report.md) | The **suggest report contract** — the versioned JSON shape `pg-sprite suggest` emits for offline advice: the typed caveat vocabulary (what changes about how you must run a safer form, and what a failed step leaves behind), the typed guidance codes for rewrites the planner cannot construct, and the operation → safer form → caveats table (pinned by test). |
| [progress-report.md](progress-report.md) | The **progress report contract** — the versioned JSON snapshot a caller receives when polling a running change through `migrate.Options.Progress` or the executor's `*WithProgress` entry points: phases and operations vocabularies, the terminal-freeze rule, server-observed and engine-measured work counters, the derived percent and ETA, and polling semantics (pinned by test). |
| [session-affinity.md](session-affinity.md) | **Why pg-sprite needs one PostgreSQL session per connection** — how a client connection maps to a session and a server backend in each pooling mode, the session state it depends on (timeouts, the table lock, a catalog-first `search_path`), what breaks behind a transaction- or statement-mode pooler, the session-affinity proof every pool runs, which endpoints pass, and how to connect. |
| [engine-role.md](engine-role.md) | The **engine-role provisioning contract** — the tiered minimum access a PostgreSQL user needs to run schema changes against tables it does not own: role membership for owner-gated DDL, schema `CREATE` for index builds and shadow objects, `SET ROLE` for owner-correct shadow creation, replication access for CDC, and the explicit list of powers the engine role must *not* have. Preflight refusals name the missing `GRANT` and point here. |
| [invalid-index-recovery.md](invalid-index-recovery.md) | The **operator runbook** for the native path's invalid-index outcomes — an invalid index the executor found or left. How the typed states are told apart, which ones `RebuildAbandonedIndex` recovers on its own (and the lock-and-identity proof that makes its drop safe), when the entry may be another actor's healthy in-flight build, and what to check when the executor could prove nothing. |
| [testing.md](testing.md) | The **test-suite guide** — how to run the suite (unit, per-major, all supported majors, compose database), current coverage, the remaining executor-phase test obligations, and the vanilla-PostgreSQL-matrix vs real-Aurora validation boundary. |
| [schemabot-integration.md](schemabot-integration.md) | The **single home for orchestrator integration** — how SchemaBot (the reference orchestrator) drives the engine: the pluggable-engine overview, the verb mappings, the concrete adapter contract, and the design constraints (OC-* invariants) the integration imposes on the core. |
| [demos/README.md](demos/README.md) | The **terminal demos** — the step-bar scenes behind the README's animated GIFs, what each shows, and how to re-record them. |

## The decided shape

pg-sprite is a **decoupled planner → router → executor** engine — not a port of any one
tool. The planner decides *what* changes, the router decides *which strategy*, and
interchangeable executors (`native`, **copy-and-swap**, **expand/contract**) decide *how*.
The governing philosophy ([design-principles.md](design-principles.md)): *safety over
speed*, *decisions not options* (sensible defaults over config knobs), a *mandatory
checksum correctness gate* before cutover, *dynamic time-based chunking*, and
*checkpoint/resume*.

1. **Classify first — optimistically, then fully.** The
   [classifier](high-level-design.md#two-migration-front-doors-optimistic-vs-classified) is the front
   door, in two forms. **Optimistic classification** (a statement-type gate + table-size
   guard, no schema model) *attempts* the change under a tight `lock_timeout` +
   `statement_timeout`; if it completes it was effectively instant/in-place, and if it
   can't it is cancelled and treated as a rewrite — the analog of Spirit's "attempt
   INSTANT/INPLACE first", adapted to a database with no instant-or-error assertion.
   **Full classification** (parse-based, `pkg/planner`) *predicts* the path up front
   (`CREATE INDEX CONCURRENTLY`, `ADD ... NOT VALID` + `VALIDATE`, fast defaults,
   `ADD PK USING INDEX`, binary-coercible type change), powering dry-run, lint, and the
   declarative diff. The deep treatment of the bounded attempt — the full
   entry-to-exit map, the size guard, and why the gamble is sane on PostgreSQL — is
   [optimistic-attempt.md](optimistic-attempt.md).
2. **Otherwise copy — and refuse honestly what the copy engine does not carry.** Genuine
   table rewrites route to our own **log-based, checksum-gated, resumable copy-and-swap**:
   a general `ALTER COLUMN TYPE` (with or without `USING`) runs through it today. The
   rewrites the engine does not carry yet (volatile-default `ADD COLUMN`, `STORED`
   generated column, relocation, repack) get a clear **refusal with the classification
   and reason** — no delegation to external copy tools. PostgreSQL does far more changes
   as native instant operations than MySQL, so the refused rewrite cases are a small
   share of real changes.
3. **Change capture is log-based.** v1 captures changes with **logical decoding** (pgoutput)
   only; clusters that cannot enable `rds.logical_replication` receive a typed refusal. A
   **trigger-based** implementation behind the same change-capture seam remains the documented
   alternative for those clusters and for slot loss on failover, but is deferred — see
   [copy-and-swap D15](copy-and-swap-design.md#d15--capture-changes-with-pgoutput) and
   [change-capture-tradeoff.md](change-capture-tradeoff.md).
4. **Two front doors, one pipeline.** *Declarative* (`diff`/`fmt`, executed by
   `migrate --desired`) takes a desired `CREATE TABLE` and derives the change by diffing
   against the live schema; *imperative* (`migrate --alter`) takes the DDL as written. Both share the **same** classify → route
   pipeline; declarative mode adds the diff step, imperative mode skips it.

See [high-level-design.md](high-level-design.md) for the conceptual architecture, then
[low-level-design.md](low-level-design.md) for the package/interface detail and the open
decisions.
