# The optimistic attempt and the table-size guard

**When the planner cannot prove a schema change is instant, pg-sprite asks the server —
under budgets that bound the cost of being wrong.** This page is the deep treatment of
that design: the full entry-to-exit map every statement walks, which routes are
size-checked and which are exempt, why a bounded "gamble" is the right design on
PostgreSQL specifically, what other schema-change tools do instead, and how the guard
relates to the copy-and-swap engine. The two front doors themselves are
introduced in
[high-level-design.md](high-level-design.md#two-migration-front-doors-optimistic-vs-classified);
what a mid-sequence failure leaves behind is
[execution-model.md](execution-model.md).

## Table of contents

- [TL;DR: the escalation ladder](#tldr-the-escalation-ladder)
- [The full map: entry to exit for every change type](#the-full-map-entry-to-exit-for-every-change-type)
  - [The walk, gate by gate](#the-walk-gate-by-gate)
  - [Exit inventory](#exit-inventory)
- [The size guard knob](#the-size-guard-knob)
- [Exempt vs guarded execution shapes](#exempt-vs-guarded-execution-shapes)
  - [Who gets size-checked](#who-gets-size-checked)
  - [The budget mechanics](#the-budget-mechanics)
- [Q&A](#qa)
  - [Aren't all native-safe changes online-safe by design, without a limit?](#arent-all-native-safe-changes-online-safe-by-design-without-a-limit)
  - [Why gamble at all? Do pg_osc and the other online tools do this?](#why-gamble-at-all-do-pg_osc-and-the-other-online-tools-do-this)
  - [Is the gamble temporary until copy-and-swap exists?](#is-the-gamble-temporary-until-copy-and-swap-exists)
  - [Why does a wrong guess cost differently on small vs large tables?](#why-does-a-wrong-guess-cost-differently-on-small-vs-large-tables)
- [Timeline: the four bounded-attempt scenarios](#timeline-the-four-bounded-attempt-scenarios)
- [What other tools do](#what-other-tools-do)
- [The invariants at a glance](#the-invariants-at-a-glance)

## TL;DR: the escalation ladder

pg-sprite executes a PostgreSQL schema change through an escalation ladder:

1. **Proof:** the planner classifies the statement. Statements already submitted in
   their safe online form (`CONCURRENTLY`, `NOT VALID`, `VALIDATE` — `online-idiom`)
   and sequences the planner substitutes itself (e.g. `CREATE INDEX` →
   `CREATE INDEX CONCURRENTLY`, [safer-sequences.md](safer-sequences.md)) run without
   any size check — what executes is a planner-authored sequence or an already-online
   form, never a blind statement.
2. **Bounded attempt:** every other executing shape — *including those the classifier
   labels `metadata-only`* — runs the submitted form blind, under two tight
   budgets — `lock_timeout` and `statement_timeout` — set with `SET LOCAL` inside the
   attempt's transaction. If the change was really instant, it succeeds in
   milliseconds. If the lock never arrives, the attempt is retried a bounded number of
   times with exponential backoff, each in a fresh transaction (the default policy is
   three attempts; `--lock-attempts 1` disables the retry). If it turns out to do real
   work (a table rewrite), the server cancels it, PostgreSQL's transactional DDL rolls
   it back cleanly, and a typed budget error surfaces at once — a statement-budget
   overrun is never retried, because repeating work that exceeded its execution
   budget is not a lock-acquisition strategy. Nothing committed, no debris. The
   classification is a prediction, not an assertion PostgreSQL honours — which is why
   even a `metadata-only` verdict earns a budget, not an exemption.
3. **The table-size guard** protects rung 2 only: above `Options.MaxTableSizeBytes`,
   the bounded attempt is refused *before any DDL runs* with a typed
   `*preflight.SizeError`, because on a big table even a losing gamble costs a full
   budget of hard downtime under `ACCESS EXCLUSIVE`
   ([why the cost scales with size](#why-does-a-wrong-guess-cost-differently-on-small-vs-large-tables)).
   An attempt whose every operation is proven catalog-only is exempt: it cannot
   lose the gamble ([who gets size-checked](#who-gets-size-checked)).

The ladder is **permanent design, not a stopgap**: the copy-and-swap engine is a rung
beside the attempt, not a replacement for it. It runs the shapes the planner proves are
rewrites; a size or budget refusal on the attempt is still a terminal refusal, not yet a
routing signal into the copy engine
([details](#is-the-gamble-temporary-until-copy-and-swap-exists)).

## The full map: entry to exit for every change type

Every DDL statement enters through one gate and leaves through a typed exit. Four
lanes cover every change type: **A** — planner-proven online work (what MySQL would
call in-place with long work), **B** — the bounded attempt, whose success means the
change was effectively *instant* (catalog-only), **C** — proven table rewrites, which
route to copy-and-swap (executed when the engine carries the operation and the run opened the
preview route with `--copy-and-swap`, refused `copy-and-swap-refused` when the run did not open
it, refused `backend-unavailable` when the engine does not carry the operation yet —
[capabilities.md](capabilities.md) says which), and
**F** — the operator's forced override, which rejoins lane B. The walkthrough below
narrates each gate; the [exit inventory](#exit-inventory) catalogs the endings.

```diagram
                              DDL statement submitted
                (imperative migrate / declarative desired-state)
                                        │
                                        ▼
                      parse: exactly one statement, or error
                                        │
                                        ▼
                      ┌─────────────────────────────────┐
                      │ planner + router: classify the  │
                      │ shape, pick a route             │
                      └────┬───────────┬───────────┬────┘
       F. FORCED OVERRIDE  │           │           │
       (operator ack) ────▶│ runs the  │           │
       submitted form as   │ bounded   │           │
       one blind attempt — │ attempt,  │           │
       joins lane B,       │ lane B    │           │
       still size-guarded  │           │           │
              ┌────────────┘           │           └────────────┐
              ▼                        ▼                        ▼
┌──────────────────────────┐ ┌─────────────────────┐ ┌──────────────────────────┐
│ A. PROVEN ONLINE IDIOM   │ │ B. UNPROVEN RESIDUE │ │ C. PROVEN REWRITE or     │
│ or SUBSTITUTED SEQUENCE  │ │ metadata-only or    │ │ UNSUPPORTED SHAPE        │
│ ("in-place, long work":  │ │ rewrite? PostgreSQL │ │ (volatile default, TYPE  │
│ CREATE INDEX → CIC,      │ │ cannot say without  │ │ w/ USING, enum removal,  │
│ planner-safer sequence)  │ │ asking the server   │ │ SET TABLESPACE, …)       │
└────────────┬─────────────┘ └──────────┬──────────┘ └────────────┬─────────────┘
             │                          │                         │
             ▼                          ▼                         ▼
   size guard: EXEMPT          size guard: table          engine carries it?
   (NoSizeLimit — long         over the limit, and not       yes │       │ no
   work on large tables        proven catalog-only?              │       ▼
   is the purpose)              no │        │ yes                │  EXIT 5: typed
             │                     │        ▼                    │  refusal backend-
             ▼                     │   EXIT 4: SizeError         │  unavailable
   partition + tier gates          │   refused BEFORE            ▼
   (typed refusal on fail)         │   any DDL — no       copy-and-swap preflight
             │                     │   lock taken         (slot, disk, shape);
             ▼                     ▼                      size guard: EXEMPT
   sequence executor:      partition + tier gates                │
   each brief step under   (typed refusal on fail)               ▼
   its budgets; the long           │                      shadow table + chunked
   build under one                 ▼                      copy + checksum +
   overall deadline        BOUNDED ATTEMPT                cutover
        │                  SET LOCAL lock_timeout                │
        │                  + statement_timeout                   ▼
        ▼                          │                      EXIT 6: success —
   EXIT 1: success          ┌──────┼───────────┐          online rewrite
   (online build            │      │           │          (copy-and-swap)
   completed) — or          ▼      ▼           ▼
   typed refusal        55P03   completes   57014
   (invalid-index       lock    in budget   statement budget:
   leftovers), or       budget      │       real work (rewrite);
   EXIT 7: step failed     │        │       cancelled + rolled
   mid-sequence            ▼        ▼       back cleanly
   (outcome: failed,   EXIT 3a:    EXIT 2:      │
   committed prefix    refusal     success —    ▼
   remains)            not-native- it really  EXIT 3b: refusal
                       safe-       was meta-  not-native-safe-
                       budget-     data-only  budget-exceeded,
                       exceeded,   (instant)  cause: statement-
                       cause:                 budget (terminal
                       lock-budget            today; not routed
                       (contended             into the copy
                       table;                 engine)
                       nothing
                       executed)
```

### The walk, gate by gate

What happens to one statement, in order:

1. **Entry.** Two front doors, one pipeline
   ([high-level-design.md](high-level-design.md#two-front-ends-declarative-and-imperative)):
   the imperative `migrate` door takes the DDL as written; the declarative
   desired-state door derives statements by diffing and feeds each one through the
   same gates below. An orchestrator embedding the library (see
   [schemabot-integration.md](schemabot-integration.md)) enters the same way. The
   doors differ before the fork, not after it. The declarative door rejects lane F
   outright (`ErrForceNotSupported`), is available through `migrate --desired` and
   `RunDesired` ([limitations.md](limitations.md)), and runs a whole-plan admission gate
   before any statement enters the walk: the plan is refused all-or-nothing when the
   plan derived at execution time is not the pinned one (`plan-fingerprint-mismatch`),
   any planned statement discards live structure (`destructive-change`), or the plan
   as a whole does not route to execute. A plan whose table does not exist routes past
   admission to the executor's greenfield create path — brief bounded steps, not the
   per-statement walk below. Past admission, each derived statement walks the same gates
   below — including the size guard, which is per-statement, never plan-level: a
   multi-statement plan can be refused at statement 3 with statements 1 and 2
   already committed (the committed prefix remains, Exit 7).
2. **Parse gate.** The statement must parse (libpg_query) and be *exactly one*
   statement — the executor accepts only a parsed `statement.Statement`, so
   multi-statement smuggling is impossible by construction. Failure ends here; the
   database was never touched.
3. **The fork.** The planner and router classify the *shape* — statement kind,
   clauses, column types — and pick a lane. No DDL has run yet:
   - **Lane A** for shapes with a proven online form: a known idiom
     (`CREATE INDEX` → `CREATE INDEX CONCURRENTLY`) or a planner-substituted safer
     sequence ([safer-sequences.md](safer-sequences.md)).
   - **Lane B** for the unproven residue: PostgreSQL gives no upfront answer to
     "instant or rewrite?", so the only way to find out is a bounded attempt.
   - **Lane C** for shapes *proven* to rewrite the table (volatile default, `TYPE`
     with `USING`, …): the statement runs through copy-and-swap — a shadow table,
     a chunked copy, a checksum, and a cutover — when the engine carries the
     operation, and the walk ends at plan time with a typed `backend-unavailable`
     refusal when it does not yet ([capabilities.md](capabilities.md)). The route is in
     preview: a run that does not open it (`--copy-and-swap`, `CopySwapOptions.Enabled`)
     is refused `copy-and-swap-refused`, cause `copy-and-swap-not-enabled`, before the
     route's preflight runs or anything is written.
   - **Lane F**, the operator's force acknowledgement (`Options.Force`, the CLI's
     `--force`), overrides the routing but not the guards: it re-enters lane B as one
     blind bounded attempt, audited and recorded in the verdict's `Forced` field.
4. **Size guard — lanes B and F only.** `preflight.CheckTable` measures the table's
   full on-disk footprint (heap + indexes + TOAST, all partitions) against
   `Options.MaxTableSizeBytes` ([the knob](#the-size-guard-knob)). Over it, the walk
   ends at Exit 4: a typed `*preflight.SizeError`, before any DDL and before any
   lock. Lane A passes `preflight.NoSizeLimit` — long work on large tables is its
   purpose. So does a lane B attempt whose every operation is proven catalog-only
   ([who gets size-checked](#who-gets-size-checked)).
5. **Partition and tier gates — every executing lane.** Partition handling is checked
   against the server version, and the connected role is checked at the privilege
   tier the routed steps actually need ([engine-role.md](engine-role.md)) — a role
   that would die mid-change is refused upfront, with the exact provisioning `GRANT`,
   instead of failing halfway through.
6. **Execution.**
   - **Lane A → sequence executor.** Each brief step runs under budgets; the long
     build (the index build itself) runs under one overall deadline with
     `lock_timeout` disabled, because snapshot waits are healthy there
     ([execution-model.md](execution-model.md)). Ends at Exit 1, at a typed refusal
     (invalid-index leftover —
     [invalid-index-recovery.md](invalid-index-recovery.md)) — or, when a step fails
     mid-sequence, at Exit 7: an operational failure (`outcome: failed`), not a
     refusal, whose committed prefix stays committed
     ([execution-model.md](execution-model.md)).
   - **Lane B → bounded attempt.** `SET LOCAL lock_timeout` + `statement_timeout`,
     then run the submitted form, retrying only a lock-timeout overrun within the bounded
     retry policy ([the budget mechanics](#the-budget-mechanics)).
     Three endings: it really was catalog-only and commits in milliseconds (Exit 2);
     the lock never arrived on a contended table across every attempt (Exit 3a, nothing
     executed); or the
     statement did real work — a rewrite — and the server cancelled it, transactional
     DDL rolling it back cleanly (Exit 3b).
7. **Every ending is typed.** Success verdicts, SQLSTATE-mapped budget refusals,
   `SizeError`, plan refusals — automation branches on codes and error types, never
   prose. The full catalog is next.

Mapping to MySQL vocabulary, since the question is often asked in those terms:
MySQL's **`INSTANT`** (metadata-only) is lane B *succeeding within budget* — the
difference is that MySQL tells you upfront and PostgreSQL only tells you by trying;
**`INPLACE` with long work** (e.g. online index build) is lane A; **`COPY`** (table
rewrite) is lane C. The whole reason lane B exists is that PostgreSQL has no upfront
assertion separating "instant" from "copy"
([why gamble at all](#why-gamble-at-all-do-pg_osc-and-the-other-online-tools-do-this)).

### Exit inventory

Every way the lane-B attempt can end, numbered as cases for the prose that
follows. The case numbers are not process exit codes: the process status for
each row is the one the [README's exit-code ladder](../README.md#exit-codes)
assigns to its outcome — 0 for a success verdict, 2 for a refusal, 1 for a
failed sequence.

| Case | Outcome | Typed as | DDL executed? |
|---|---|---|---|
| 1 | Online idiom / substituted sequence completed | Success verdict | Yes — online by proof |
| 2 | Bounded attempt completed within budget | Success verdict | Yes — it was catalog-only |
| 3a | Lock not granted within `lock_timeout` on any attempt, or a transaction held the table for the whole wait outside the lock queue, so the lock was never requested | `reason: not-native-safe-budget-exceeded`, `cause: lock-budget` (SQLSTATE `55P03` when the lock was requested and timed out; no SQLSTATE when it was never requested; executor code `budget-lock-exceeded` in both) | No — nothing executed |
| 3b | Statement ran past `statement_timeout` | `reason: not-native-safe-budget-exceeded`, `cause: statement-budget` (SQLSTATE `57014`; executor code `budget-statement-exceeded`) | No — rolled back cleanly |
| 4 | Table exceeds the size limit | `reason: not-native-safe-table-too-large` (a typed `*preflight.SizeError` underneath) | No — refused before any DDL, no lock taken |
| 5 | Shape routes to an unimplemented strategy or to a copy-and-swap route the run did not open, or is refused by a plan/partition/tier gate | Typed plan refusal | No |
| 6 | Copy-and-swap rewrite completes online | `outcome: executed-via-copy-and-swap` | Yes — shadow table + cutover |
| 7 | Sequence stopped mid-flight (step failed, external cancellation) | `outcome: failed` + executor `code`, exit code 1 | **Partially** — the committed prefix remains ([execution-model.md](execution-model.md)) |

Which field is the contract depends on the layer. `outcome` and `reason` (plus
`cause`, which distinguishes 3a from 3b) are the verdict surface — the fields
automation matches on. The executor `code` values (`budget-lock-exceeded`,
`budget-statement-exceeded`, `execution-failed`, …) are the layer underneath and
surface on `outcome: failed`. SQLSTATE is the PostgreSQL layer beneath both. A
matcher written against the wrong layer never fires.

Per refusal, the operational move an orchestrator makes
([schemabot-integration.md](schemabot-integration.md)):

| Refusal | What an orchestrator does |
|---|---|
| `not-native-safe-budget-exceeded`, `cause: lock-budget` | Transient — the engine's own bounded retries are already exhausted; retry off-peak, same plan |
| `not-native-safe-budget-exceeded`, `cause: statement-budget` | Terminal today; not yet routed into copy-and-swap |
| `not-native-safe-table-too-large` | Policy — an operator raises the threshold deliberately |
| `insufficient-privileges` | Operator action — `detail` names the exact `GRANT` |
| `backend-unavailable`, `cause: add-column-probe-locked` | Transient — a column add's proof met another session's lock; plan and run the same statement again once the lock is released |
| `destructive-change`, `plan-fingerprint-mismatch`, `backend-unavailable` with no cause, `copy-and-swap-refused` | Human decision — never auto-retried |

## The size guard knob

The limit is policy, not capability — one number, set by the embedding caller:

- **Knob:** `Options.MaxTableSizeBytes` (`pkg/migrate`); the CLI exposes it as
  `--max-table-size`.
- **Default:** 1 GiB (`DefaultOptions`) — a default to tune, not a recommendation.
  The consequence is worth meeting here rather than in production: at the default,
  widening a `varchar` on a table over 1 GiB is refused until the operator raises
  the threshold, because the change runs as a blind bounded attempt
  ([limitations.md](limitations.md)). Adding a nullable column or dropping one is
  not refused: PostgreSQL runs those on the catalog alone.
- **What it measures:** the table's full on-disk footprint — heap, indexes, and
  TOAST, across all partitions (`preflight.CheckTable`, `pkg/preflight`).
- **Validation:** the value must be positive; a zero or negative value is rejected at
  the front door, before any database work.
- **Enforcement point:** before any DDL statement is issued. Above the limit the
  caller gets a typed `*preflight.SizeError` and no lock was ever taken.

The refusal means pg-sprite cannot *prove* the change is instant at that size — not
that the change is unsafe. On a table you operate deliberately, raising the limit is
the sanctioned way to converge a bounded-attempt change
([limitations.md](limitations.md)).

## Exempt vs guarded execution shapes

### Who gets size-checked

The size guard applies to exactly the executions that run the submitted form as one
blind statement under `ACCESS EXCLUSIVE` — however confidently the planner classified
it — unless every operation in it is proven catalog-only (`sizeGuardApplies` in
`pkg/migrate`):

| Execution shape | Size-guarded? | Why |
|---|---|---|
| Planner-proven online idiom (e.g. `CREATE INDEX CONCURRENTLY`) | No — passes `preflight.NoSizeLimit` | Long work on large tables is its *purpose*; every brief step is still budget-bounded |
| Substituted safer sequence (planner replaced the submitted form) | No — passes `preflight.NoSizeLimit` | Same: the sequence is the proof |
| Every operation proven catalog-only (`proven_catalog_only` on each decision) | No — passes `preflight.NoSizeLimit` | What executes cannot rewrite or read the table, so a wrong guess costs the same on any size. Still budget-bounded |
| Any other blind bounded attempt of the submitted form | **Yes** | Safety comes from the budget, and the budget's worst case scales with table size |
| **Forced** run (operator acknowledged override) | **Yes** | A forced run bypasses shape admission but not the size guard — it is still one blind bounded attempt |

An operation is proven catalog-only when PostgreSQL has no path that touches the
table's rows or runs user code. `DROP COLUMN`, `DROP DEFAULT`, `DROP NOT NULL`,
`DROP CONSTRAINT`, and `ALTER INDEX ... RENAME TO` always qualify. The rest
qualify only on what the server proves against the live table, for each plan:

| Operation | Proven catalog-only when |
|---|---|
| `ADD COLUMN` | Its probe proved it adds in place and checks no `NOT NULL` against every row. Its default is a literal or a non-volatile built-in such as `now()`, evaluated once. |
| `SET DEFAULT` | Its probe proved the new default refers to nothing a user defined, the column's type included. |
| `ADD CONSTRAINT ... CHECK ... NOT VALID` | Its probe proved the expression refers to nothing a user defined. |
| `ADD CONSTRAINT ... FOREIGN KEY ... NOT VALID` | Always: it checks no row and runs no user code. |
| `ALTER COLUMN ... TYPE` | The change is binary coercible, such as widening a `varchar` or raising a `numeric` precision at the same scale. No index, key, `CHECK`, or stored generated column reads the column, and it is not between `timestamp` and `timestamptz`. |
| `ALTER COLUMN ... SET NOT NULL` | It is the statement's only operation, and either a validated `CHECK (column IS NOT NULL)` covers the table and every partition, or the column is already `NOT NULL` on the table and every partition or inheritance child with no helper check left, in which case `migrate --alter` runs nothing. The proof is read before the statement runs, and another operation in the same statement could drop that check or that `NOT NULL`. |

"Nothing a user defined" means no domain, and no function, cast, or operator
outside the built-in catalog. An enum type counts as built in. A built-in that
reads a whole table, `table_to_xml`, `schema_to_xml`, `database_to_xml`, and
their `xmlschema` forms, counts as user code. The `ADD COLUMN`, `SET DEFAULT` and
`CHECK` proofs are probes: each runs on a scratch copy of the table inside a
transaction that is rolled back, and never waits for a lock. The type change and
`SET NOT NULL` proofs are catalog reads of the indexes, keys and checks on the
column. A proof that errors, times out, or is refused proves nothing, and the
operation stays guarded.

A safer sequence is not catalog-only as a whole, since its `VALIDATE` reads every
row, so it carries `catalog_only_steps`: the steps around the validation that are.
A consumer that limits table size can let those steps through. The
[plan report](plan-report.md) shows both marks per decision.

A catalog-only change still takes a strong lock: `ACCESS EXCLUSIVE` on the table,
except a `NOT VALID` foreign key, which takes `SHARE ROW EXCLUSIVE` on both tables.
The attempt's lock timeout and retry bound the wait for the lock as for every other
statement.

Event triggers are outside the proof. An enabled event trigger that fires on
`ALTER TABLE` runs its own code under the statement's lock, on a table of any size,
so the size guard would not bound it on a small table either. The attempt's budget
bounds it as it bounds every other statement: a trigger that runs too long is
cancelled and the statement rolls back. Managed services such as Supabase install
event triggers of their own, so excluding them would turn the exemption off there.

The axis is not proof-versus-bet — `metadata-only` is a proof-shaped word on a
guarded route. The guard hedges against the classifier being *wrong*, not against the
absence of a classification: a classification is a prediction from parse plus catalog
introspection, and if the prediction misses (a version edge, an unexpected type, an
extension-owned column), the statement rewrites the table under `ACCESS EXCLUSIVE` —
exactly Case 3 of [the timelines](#timeline-the-four-bounded-attempt-scenarios). The
exempt set is exempt because what executes can never produce Case 3, no matter how
wrong the plan is: a planner-authored sequence or an already-online form never holds
`ACCESS EXCLUSIVE` for the long work, and a catalog-only operation has no long work
to do. Its mark comes from PostgreSQL itself, not the classifier: the probe that
adds the column to an empty copy of the table, or an operation the server only ever
runs on the catalog.

Per planner `reason`, the same rule (a docs test in `pkg/migrate` pins this table
against `sizeGuardApplies`):

| planner `reason` | Size-guarded? |
|---|---|
| `metadata-only` | **Yes** — a blind bounded attempt of the submitted form, unless every decision in the plan is `proven_catalog_only` |
| `fast-default` | **Yes** — same, with the same exemption |
| `binary-coercible` | **Yes** — same |
| `app-breaking-rename` | **Yes** — same, but only under `--force SCHEMA.TABLE`: without it the rename is refused `rewrite-required` (and a lint error) because it breaks running application code the moment it commits |
| `partition-parent-lock` | **Yes** — same |
| `online-idiom` | No — the submitted form is already the safe native shape |
| `safer-idiom` | No — the planner substituted its own sequence (without a constructible rewrite the statement does not execute at all: `rewrite-required`) |
| `no-online-form` | n/a — only on a plan statement refused `unsupported-partitioned-parent`; the run refuses it the same way unless it accepts the blocking lock |
| `volatile-default` | n/a — routes to copy-and-swap, which the size guard does not cover |
| `generated-stored` | n/a — same |
| `type-rewrite` | n/a — same |
| `relocation` | n/a — same |
| `replica-identity` | n/a — refused at plan time |
| `dependent-view` | n/a — refused at plan time |
| `dependent-policy` | n/a — refused at plan time |
| `dependent-trigger` | n/a — refused at plan time |
| `dependent-rule` | n/a — refused at plan time |
| `dependent-publication` | n/a — refused at plan time |
| `dependent-generated-column` | n/a — refused at plan time |
| `partition-key` | n/a — refused at plan time |
| `not-null-without-default` | n/a — refused at plan time |
| `column-limit` | n/a — refused at plan time |
| `tablespace-not-found` | n/a — refused at plan time |
| `tablespace-create-denied` | n/a — refused at plan time |
| `cascading-drop` | n/a — refused at plan time |
| `unsupported-operation` | n/a — refused at plan time |

To check your own DDL, ask the planner — the classification is in the dry-run
verdict:

```console
$ pg-sprite migrate --dry-run --json --alter 'ALTER TABLE t ADD COLUMN c int' \
    | jq -r '.statements[].decisions[].reason'
metadata-only
```

`NoSizeLimit` is "a size limit no PostgreSQL relation can exceed" (`math.MaxInt64`);
it and `SizeError` live in `pkg/preflight`.

### The budget mechanics

The bounded attempt (`pkg/executor`'s optimistic front door) runs under two timers,
applied with `SET LOCAL` inside the attempt's transaction so session defaults cannot
weaken them:

- **`lock_timeout`** — how long we will wait to *acquire* the `ACCESS EXCLUSIVE`
  lock. Overrun ⇒ SQLSTATE `55P03`, typed as "the table is too contended for a blind
  attempt right now". Nothing was executed. This is the one failure the attempt
  retries: `executor.RetryPolicy` bounds the attempts (`DefaultRetryPolicy` is three,
  with exponential backoff from 100 ms capped at 1 s; the CLI flags are
  `--lock-attempts`, `--lock-backoff`, `--lock-backoff-max`), each attempt is a new
  transaction, and the `*BudgetError` returned when every attempt fails carries the
  attempt count.
- **`statement_timeout`** — how long the DDL may *run while holding* the lock.
  Overrun ⇒ SQLSTATE `57014`, typed as "the change is doing real work — a rewrite —
  not an in-place catalog change". Rolled back cleanly.

PostgreSQL errors are matched by SQLSTATE only, never message text. The outcomes have
stable codes — `budget-lock-exceeded` and `budget-statement-exceeded` (`pkg/executor`)
— and a budget error is **a refusal input, not an operational failure**: the caller
turns it into a verdict with `reason: not-native-safe-budget-exceeded` and
`cause: lock-budget` or `cause: statement-budget` — the fields automation matches on.
`DefaultOptions` budgets the brief attempt at 3 s of lock wait and 30 s of statement
runtime.

## Q&A

### Aren't all native-safe changes online-safe by design, without a limit?

Only the shapes whose *executed form* cannot do long work under the lock.
**Exemption comes from what executes — an already-online submitted form
(`online-idiom`), a substituted safe sequence (`safer-idiom`), or operations
PostgreSQL runs on the catalog alone (`proven_catalog_only`) — never from
classification confidence. Everything else that executes is size-checked,
including a `metadata-only` change with no catalog-only proof, such as a table
option.** Above the limit the attempt is not
even made — the typed `SizeError` is returned before any DDL runs. The full rule, per
execution shape and per planner `reason`, is
[who gets size-checked](#who-gets-size-checked).

### Why gamble at all? Do pg_osc and the other online tools do this?

The gamble exists because of a PostgreSQL-specific gap, and it is sane because of a
PostgreSQL-specific strength:

- **The gap: PostgreSQL has no `ALGORITHM=INSTANT` equivalent.** On MySQL you can
  assert `ALTER TABLE ... ALGORITHM=INSTANT` and the server *refuses upfront, for
  free*, if it cannot comply — which is why Spirit's instant-first strategy is not a
  gamble. PostgreSQL offers no such assertion: the same `ALTER` syntax is instant or
  a full rewrite depending on the clause, the column type, and the server version.
  The classifier proves many shapes; the residue can only be resolved by asking the
  server — i.e. attempting it.
- **The strength: transactional DDL.** A cancelled PostgreSQL DDL statement rolls
  back completely — no half-built table, no orphaned metadata, no debris. The failed
  probe is genuinely free (modulo the blocked-traffic window,
  [below](#why-does-a-wrong-guess-cost-differently-on-small-vs-large-tables)). MySQL
  DDL is not transactional in this way, which is one reason MySQL tooling prefers
  upfront refusal over attempt-and-rollback.

Other tools answer the same uncertainty differently
([what other tools do](#what-other-tools-do)): the copy-based tools always pay the
maximum cost (full copy-and-swap even for a metadata-only change); pgroll
restructures the workflow itself. pg-sprite's answer — pay a cheap bounded probe
first — is only available *because* PostgreSQL makes the probe cheap to lose.

### Is the gamble temporary until copy-and-swap exists?

No — it's permanent. The optimistic attempt and copy-and-swap solve different
problems, and the attempt stays the cheapest first rung even after the copy engine
exists.

**Why the attempt survives:** a large class of PostgreSQL changes really are
metadata-only (add nullable column, add column with non-volatile default on PG11+,
type widenings the classifier can't prove for every version/edge). Forcing those
through copy-and-swap means paying a full table rewrite — hours on a big table — for
a change that would have completed in milliseconds under a `lock_timeout`. The
copy-based tools' "always copy" model is the maximally expensive answer to
uncertainty; pg-sprite's design is to pay the cheap probe first, and PostgreSQL's
transactional DDL makes the failed probe genuinely free.

**What copy-and-swap changes today:** the shapes the planner *proves* are rewrites
(lane C) now have an online path. The router sends them to the copy-and-swap backend,
which runs them through a shadow table when the engine carries the operation and the
run opened the preview route, and refuses them `backend-unavailable` when it does not
carry it yet ([capabilities.md](capabilities.md) says which); the size guard does not
apply there.

**What has not changed yet:** the *meaning* of a refused attempt. When the size guard
or the budget refuses a lane B attempt, that is still a dead end — the caller sees a
terminal refusal, because nothing routes the refused statement on to the copy engine.
Making that refusal a routing signal ("this shape couldn't be proven or cheaply
attempted, so fall through to copy-and-swap") would turn the ladder into
proof → bounded attempt → copy, instead of proof → bounded attempt → refuse. If it
lands, the size guard is not deleted either: it stops being a hard ceiling and becomes
the threshold that decides *which engine* runs.

One nuance: "route to copy" isn't automatically "safe to proceed" —
copy-and-swap on a multi-TB table has its own cost (disk headroom, replication lag,
cutover risk). The routing moves the decision to an engine that is online *by
construction* rather than online *by luck*.

### Why does a wrong guess cost differently on small vs large tables?

The *budget* is the same, but what the budget buys differs. The wrong-guess cost is
"how long did we hold `ACCESS EXCLUSIVE` before finding out" — and that's where table
size bites, because a rewrite's duration scales with size while the budget doesn't.

- On a **small table**, the worst case is "the rewrite finished, slightly slower than
  a metadata change" — a small rewrite completes inside the statement budget, so a
  "wrong" guess still *succeeds*, cheaply.
- On a **big table**, the worst case is "full budget of hard downtime, then rollback,
  guaranteed" — the rewrite cannot finish inside any sane budget by construction, so
  the attempt burns the entire statement budget holding `ACCESS EXCLUSIVE`, blocking
  every read and write, and then rolls back having achieved nothing.

Two amplifiers make the big-table case worse than "one statement waits":

- **`ACCESS EXCLUSIVE` queues everything.** While the rewrite churns, every read and
  write on the table blocks. And PostgreSQL's lock queue is fair: even *after* the
  rollback releases the lock, the pile-up drains serially — the outage echo outlasts
  the attempt.
- **The rollback is clean but not free.** Transactional DDL means no debris, but the
  blocked-traffic window already happened; you can't roll back an outage.

The size guard exists to make that case unreachable: above the limit, the gamble's
downside is no longer bounded-and-tolerable, so we don't roll the dice at all.

## Timeline: the four bounded-attempt scenarios

```diagram
Case 1 — guess right (metadata-only), any table size
────────────────────────────────────────────────────
t0        t0+ms
│ acquire │ catalog-only update │ commit
│ AEL     │ (no data touched)   │
└─────────┴─────────────────────┘
Traffic blocked: milliseconds. This is the payoff case.

Case 2 — guess wrong, SMALL table (rewrite fits in budget)
──────────────────────────────────────────────────────────
t0        t0+ms                    t0+~1s
│ acquire │ rewrite all rows       │ commit
│ AEL     │ (small ⇒ fast)         │
└─────────┴────────────────────────┘
Traffic blocked: ~1s. "Wrong" guess still *succeeds* —
a small rewrite completes inside the budget. Tolerable.

Case 3 — guess wrong, BIG table, NO size guard
──────────────────────────────────────────────
t0        t0+ms                        budget end (e.g. +30s)
│ acquire │ rewrite churns, table 100% │ statement_timeout
│ AEL     │ locked: reads+writes queue │ fires → ROLLBACK
└─────────┴────────────────────────────┴──────────────────┘
Traffic blocked: the ENTIRE budget — and you get nothing
for it. The rewrite was never going to finish; you paid a
full-budget outage just to learn the guess was wrong.

Case 4 — BIG table, WITH size guard
───────────────────────────────────
t0
│ size check: table > limit → typed SizeError
└─ refuse. No lock taken, no DDL run, zero stall.
```

(`AEL` = `ACCESS EXCLUSIVE` lock. A fifth outcome — the lock is never *granted*
within `lock_timeout` because the table is contended — refuses with
`reason: not-native-safe-budget-exceeded` (`cause: lock-budget`) before any DDL
effect, at the cost of briefly queueing other waiters behind the lock request.)

## What other tools do

| Tool | Model | Cost of uncertainty |
|---|---|---|
| **pg-sprite** | Proof, then bounded attempt; proven rewrites run through copy-and-swap | Cheap probe; wrong guess bounded by budget and size guard |
| **pg-osc** (PostgreSQL) | Always copy-and-swap (shadow table + triggers/logical replay + cutover) | Maximum: full copy even for a metadata-only change |
| **pgroll** (PostgreSQL) | Expand/contract: versioned views over an evolving physical schema | No gamble, but the application must participate in the two-phase workflow |
| **pt-osc / gh-ost** (MySQL) | Always copy-and-swap | Same maximum-cost answer; built for a world without transactional DDL |
| **Spirit** (MySQL) | `ALGORITHM=INSTANT` first, fall back to copy | Not a gamble: MySQL refuses the instant assertion upfront, for free |

The column that explains pg-sprite's divergence: PostgreSQL's transactional DDL makes
a *failed attempt* cheap, and its lack of an `INSTANT` assertion makes an *upfront
answer* impossible. The bounded attempt is the design that exploits the strength to
cover the gap.

## The invariants at a glance

The canonical, testable registry is [invariants.md](invariants.md); the ones this
page rests on:

1. **The size check precedes all DDL.** Above the limit, the refusal is a typed
   `*preflight.SizeError` returned before any statement is issued — no lock is taken.
2. **Proof-exempt, attempt-guarded.** Planner-proven idioms, substituted sequences,
   and attempts made only of proven catalog-only operations pass `NoSizeLimit`;
   every other blind attempt of the submitted form — including forced runs — is
   size-guarded.
3. **Budgets are non-negotiable.** `lock_timeout` and `statement_timeout` are applied
   with `SET LOCAL` inside the attempt's transaction, regardless of session defaults.
4. **Typed outcomes, SQLSTATE matching.** Budget overruns map `55P03`/`57014` to
   stable codes; automation never branches on error prose.
5. **A budget refusal is not a failure.** Budget and size errors are refusal inputs
   that become not-native-safe verdicts; they are terminal, not routing signals into
   copy-and-swap ([why](#is-the-gamble-temporary-until-copy-and-swap-exists)).
6. **The limit must be runnable.** `Options.MaxTableSizeBytes` must be positive;
   misconfiguration is rejected at the front door, before any database work.
